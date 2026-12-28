package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

const (
	stateDiskInterval     = 15 * time.Second
	stateDiskReadDeadline = 5 * time.Second
	stateDiskSendBound    = 10 * time.Second

	stateDiskMinCriticalBytes   = 256 << 20
	stateDiskMinWarningBytes    = 1 << 30
	stateDiskMinMarginBytes     = 256 << 20
	stateDiskMarginBytesPerFile = 64 << 20
)

const (
	stateDiskLevelOK       = "ok"
	stateDiskLevelWarning  = "warning"
	stateDiskLevelCritical = "critical"
	stateDiskLevelUnknown  = "unknown"

	stateDiskReasonNotSampled  = "not_sampled"
	stateDiskReasonReadFailed  = "read_failed"
	stateDiskReasonReadTimeout = "read_timeout"
	stateDiskReasonChanged     = "file_system_changed"
	stateDiskReasonMembership  = "membership_incomplete"
	stateDiskReasonOverdue     = "overdue"
	stateDiskReasonAbsent      = "absent"
)

var errStateDiskChanged = errors.New("the file system of a state file changed after the scheduler started")

type stateDiskFile struct {
	Device uint64
	Inode  uint64
	Size   uint64
}

type stateDiskSpace struct {
	Available   uint64
	TotalBlocks uint64
}

type stateDiskThresholds struct {
	Warning  uint64
	Critical uint64
	Recovery uint64
}

func stateDiskThresholdsFor(size uint64, files int) stateDiskThresholds {
	critical := max(size, stateDiskMinCriticalBytes)
	warning := max(2*size, stateDiskMinWarningBytes)
	margin := max(uint64(files)*stateDiskMarginBytesPerFile, stateDiskMinMarginBytes)
	return stateDiskThresholds{Warning: warning, Critical: critical, Recovery: warning + margin}
}

func (t stateDiskThresholds) level(available uint64) string {
	switch {
	case available <= t.Critical:
		return stateDiskLevelCritical
	case available <= t.Warning:
		return stateDiskLevelWarning
	}
	return stateDiskLevelOK
}

func stateDiskLevelRank(level string) int {
	switch level {
	case stateDiskLevelCritical:
		return 2
	case stateDiskLevelWarning:
		return 1
	}
	return 0
}

type stateDiskReading struct {
	file       stateDiskFile
	space      stateDiskSpace
	thresholds stateDiskThresholds
	absent     []*stateDiskMember
	err        error
}

type stateDiskReadResult struct {
	job      *stateDiskReadJob
	reading  stateDiskReading
	finished time.Time
}

type stateDiskReadJob struct {
	role     *stateDiskMember
	group    *stateDiskGroup
	started  time.Time
	deadline time.Time
	expired  bool
}

type stateDiskMember struct {
	index   int
	role    string
	path    string
	journal bool
	group   *stateDiskGroup
	job     *stateDiskReadJob
	reason  string
}

func (m *stateDiskMember) missing(err error) bool {
	return m.journal && errors.Is(err, fs.ErrNotExist)
}

type stateDiskGroup struct {
	device     uint64
	members    []*stateDiskMember
	job        *stateDiskReadJob
	round      uint64
	level      string
	reason     string
	available  uint64
	thresholds stateDiskThresholds
	sampledAt  time.Time
	validUntil time.Time
	announced  string
	episode    uint64
}

func (g *stateDiskGroup) roles() []string {
	out := make([]string, 0, len(g.members))
	for _, m := range g.members {
		out = append(out, m.role)
	}
	return out
}

func (g *stateDiskGroup) label() string { return strings.Join(g.roles(), ", ") }

type stateDiskFileSystemView struct {
	Roles          []string `json:"roles"`
	Level          string   `json:"level"`
	Reason         string   `json:"reason,omitempty"`
	SampledAt      string   `json:"sampled_at,omitempty"`
	AvailableBytes *uint64  `json:"available_bytes,omitempty"`
	WarningBytes   uint64   `json:"warning_bytes,omitempty"`
	CriticalBytes  uint64   `json:"critical_bytes,omitempty"`
	RecoveryBytes  uint64   `json:"recovery_bytes,omitempty"`
	AnnouncedLevel string   `json:"announced_level,omitempty"`
}

type stateDiskView struct {
	IntervalSeconds int                       `json:"interval_seconds"`
	FileSystems     []stateDiskFileSystemView `json:"file_systems"`
}

type stateDiskSnapshotEntry struct {
	view       stateDiskFileSystemView
	validUntil time.Time
}

type stateDiskMonitor struct {
	interval     time.Duration
	readDeadline time.Duration
	sendBound    time.Duration
	readFile     func(path string) (stateDiskFile, error)
	readSpace    func(path string) (stateDiskSpace, error)
	logf         func(format string, a ...any)

	members  []*stateDiskMember
	groups   []*stateDiskGroup
	lanes    []*stateDiskLane
	reads    chan stateDiskReadResult
	sends    chan stateDiskSendResult
	round    uint64
	nextTick time.Time
	snapshot atomic.Pointer[[]stateDiskSnapshotEntry]
}

func newStateDiskMonitor(layout storageLayout, notifier *MultiNotifier) *stateDiskMonitor {
	m := &stateDiskMonitor{
		interval:     stateDiskInterval,
		readDeadline: stateDiskReadDeadline,
		sendBound:    stateDiskSendBound,
		readFile:     readStateDiskFile,
		readSpace:    readStateDiskSpace,
		logf:         func(format string, a ...any) { fmt.Printf("[state-disk] "+format+"\n", a...) },
	}
	for i, spec := range layout.Files {
		if spec.InMemory || spec.Canonical == "" {
			continue
		}
		m.members = append(m.members, &stateDiskMember{index: i, role: string(spec.Role), path: spec.Canonical, reason: stateDiskReasonNotSampled})
	}
	for i, spec := range layout.journalFiles() {
		m.members = append(m.members, &stateDiskMember{index: len(layout.Files) + i, role: string(spec.Role) + " journal", path: spec.Path, journal: true, reason: stateDiskReasonNotSampled})
	}
	if len(m.members) == 0 {
		return nil
	}
	for _, d := range notifier.ownerDMDestinations() {
		m.lanes = append(m.lanes, &stateDiskLane{dest: d, confirmed: map[*stateDiskGroup]uint64{}, deferred: map[*stateDiskGroup]*stateDiskNotice{}})
	}
	m.reads = make(chan stateDiskReadResult, 2*len(m.members))
	m.sends = make(chan stateDiskSendResult, len(m.lanes))
	m.publish()
	return m
}

func (m *stateDiskMonitor) run(ctx context.Context) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-m.reads:
			m.finishRead(r)
		case s := <-m.sends:
			m.finishSend(s)
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		m.expireReads(now)
		m.startReads(now)
		m.publish()
		m.serviceLanes(ctx, now)
		timer.Reset(max(time.Until(m.nextWake()), 0))
	}
}

func (m *stateDiskMonitor) nextWake() time.Time {
	wake := m.nextTick
	earlier := func(t time.Time) {
		if t.Before(wake) {
			wake = t
		}
	}
	for _, job := range m.outstandingReads() {
		if !job.expired {
			earlier(job.deadline)
		}
	}
	for _, l := range m.lanes {
		if l.active != nil && !l.active.overdue {
			earlier(l.active.overdueAt)
		}
	}
	return wake
}

func (m *stateDiskMonitor) outstandingReads() []*stateDiskReadJob {
	var out []*stateDiskReadJob
	for _, member := range m.members {
		if member.job != nil {
			out = append(out, member.job)
		}
	}
	for _, g := range m.groups {
		if g.job != nil {
			out = append(out, g.job)
		}
	}
	return out
}

func (m *stateDiskMonitor) expireReads(now time.Time) {
	for _, job := range m.outstandingReads() {
		if !job.expired && now.After(job.deadline) {
			m.expireRead(job)
		}
	}
}

func (m *stateDiskMonitor) expireRead(job *stateDiskReadJob) {
	job.expired = true
	if job.group != nil {
		m.setUnknown(job.group, stateDiskReasonReadTimeout, fmt.Errorf("the reading did not finish within %s", m.readDeadline))
		return
	}
	m.setUnresolved(job.role, stateDiskReasonReadTimeout, fmt.Errorf("the file system lookup did not finish within %s", m.readDeadline))
}

func (m *stateDiskMonitor) startReads(now time.Time) {
	if !now.Before(m.nextTick) {
		m.round++
		m.nextTick = m.nextTick.Add(m.interval)
		if !m.nextTick.After(now) {
			m.nextTick = now.Add(m.interval)
		}
		for _, member := range m.members {
			if member.group == nil && member.job == nil {
				m.startLookup(member, now)
			}
		}
		for _, g := range m.groups {
			m.startGroupRead(g, now)
		}
		return
	}
	for _, member := range m.members {
		if member.group == nil && member.job != nil && !member.job.expired {
			return
		}
	}
	for _, g := range m.groups {
		m.startGroupRead(g, now)
	}
}

func (m *stateDiskMonitor) newJob(now time.Time) *stateDiskReadJob {
	return &stateDiskReadJob{started: now, deadline: now.Add(m.readDeadline)}
}

func (m *stateDiskMonitor) startLookup(member *stateDiskMember, now time.Time) {
	job := m.newJob(now)
	job.role = member
	member.job = job
	path := member.path
	go func() {
		file, err := m.readFile(path)
		m.reads <- stateDiskReadResult{job: job, reading: stateDiskReading{file: file, err: err}, finished: time.Now()}
	}()
}

func (m *stateDiskMonitor) startGroupRead(g *stateDiskGroup, now time.Time) {
	if g.job != nil || g.round == m.round || len(g.members) == 0 {
		return
	}
	g.round = m.round
	job := m.newJob(now)
	job.group = g
	g.job = job
	device := g.device
	members := slices.Clone(g.members)
	go func() {
		reading := m.readGroup(device, members)
		m.reads <- stateDiskReadResult{job: job, reading: reading, finished: time.Now()}
	}()
}

func (m *stateDiskMonitor) readGroup(device uint64, members []*stateDiskMember) stateDiskReading {
	seen := make(map[uint64]bool, len(members))
	var absent []*stateDiskMember
	var size uint64
	path := ""
	for _, member := range members {
		file, err := m.readFile(member.path)
		if member.missing(err) {
			absent = append(absent, member)
			continue
		}
		if err != nil {
			return stateDiskReading{err: err}
		}
		if file.Device != device {
			return stateDiskReading{err: errStateDiskChanged}
		}
		if !seen[file.Inode] {
			seen[file.Inode] = true
			size += file.Size
		}
		if path == "" {
			path = member.path
		}
	}
	if path == "" {
		return stateDiskReading{absent: absent}
	}
	space, err := m.readSpace(path)
	if err != nil {
		return stateDiskReading{err: err}
	}
	if space.TotalBlocks == 0 {
		return stateDiskReading{err: errors.New("the file system reports no usable size")}
	}
	return stateDiskReading{space: space, thresholds: stateDiskThresholdsFor(size, len(seen)), absent: absent}
}

func (m *stateDiskMonitor) finishRead(r stateDiskReadResult) {
	job := r.job
	if !job.expired && r.finished.After(job.deadline) {
		m.expireRead(job)
	}
	if job.group == nil {
		m.finishLookup(job, r.reading)
		return
	}
	g := job.group
	g.job = nil
	if job.expired {
		return
	}
	switch {
	case errors.Is(r.reading.err, errStateDiskChanged):
		m.setUnknown(g, stateDiskReasonChanged, r.reading.err)
	case r.reading.err != nil:
		m.setUnknown(g, stateDiskReasonReadFailed, r.reading.err)
	default:
		for _, member := range r.reading.absent {
			member.group, member.reason = nil, stateDiskReasonAbsent
			g.members = slices.DeleteFunc(g.members, func(o *stateDiskMember) bool { return o == member })
		}
		if len(g.members) > 0 {
			m.accept(g, job, r)
		}
	}
}

func (m *stateDiskMonitor) finishLookup(job *stateDiskReadJob, reading stateDiskReading) {
	member := job.role
	member.job = nil
	if job.expired {
		return
	}
	if member.missing(reading.err) {
		member.reason = stateDiskReasonAbsent
		return
	}
	if reading.err != nil {
		m.setUnresolved(member, stateDiskReasonReadFailed, reading.err)
		return
	}
	for _, g := range m.groups {
		if g.device == reading.file.Device {
			member.group = g
			break
		}
	}
	if member.group == nil {
		member.group = &stateDiskGroup{device: reading.file.Device, level: stateDiskLevelUnknown, reason: stateDiskReasonNotSampled}
		m.groups = append(m.groups, member.group)
	}
	g := member.group
	g.members = append(g.members, member)
	sort.Slice(g.members, func(i, j int) bool { return g.members[i].index < g.members[j].index })
}

func (m *stateDiskMonitor) membershipComplete() bool {
	for _, member := range m.members {
		if member.group == nil && member.reason != stateDiskReasonAbsent {
			return false
		}
	}
	return true
}

func (m *stateDiskMonitor) accept(g *stateDiskGroup, job *stateDiskReadJob, r stateDiskReadResult) {
	t := r.reading.thresholds
	available := r.reading.space.Available
	level, reason := t.level(available), ""
	complete := m.membershipComplete()
	if level == stateDiskLevelOK && !complete {
		level, reason = stateDiskLevelUnknown, stateDiskReasonMembership
	}
	if level != g.level || reason != g.reason {
		if level == stateDiskLevelUnknown {
			m.logf("%s: level unknown (%s): the file system of another state file is not known yet", g.label(), reason)
		} else {
			m.logf("%s: level %s, %s available (warning at %s, critical at %s, recovery above %s)", g.label(), level, formatStateDiskBytes(available), formatStateDiskBytes(t.Warning), formatStateDiskBytes(t.Critical), formatStateDiskBytes(t.Recovery))
		}
	}
	g.level, g.reason = level, reason
	g.available, g.thresholds = available, t
	g.sampledAt = r.finished
	g.validUntil = job.started.Add(m.interval + m.readDeadline)

	if stateDiskLevelRank(level) > stateDiskLevelRank(g.announced) {
		if g.announced == "" {
			g.episode++
		}
		g.announced = level
		m.announce(g)
		return
	}
	if g.announced != "" && complete && available > t.Recovery {
		g.announced = ""
		m.announceRecovery(g)
	}
}

func (m *stateDiskMonitor) setUnknown(g *stateDiskGroup, reason string, err error) {
	if g.level != stateDiskLevelUnknown || g.reason != reason {
		m.logf("%s: level unknown (%s): %v", g.label(), reason, err)
	}
	g.level, g.reason = stateDiskLevelUnknown, reason
}

func (m *stateDiskMonitor) setUnresolved(member *stateDiskMember, reason string, err error) {
	if member.reason != reason {
		m.logf("%s: level unknown (%s): %v", member.role, reason, err)
	}
	member.reason = reason
}

func (m *stateDiskMonitor) publish() {
	type indexed struct {
		index int
		entry stateDiskSnapshotEntry
	}
	var rows []indexed
	for _, g := range m.groups {
		if len(g.members) == 0 {
			continue
		}
		view := stateDiskFileSystemView{Roles: g.roles(), Level: g.level, Reason: g.reason, AnnouncedLevel: g.announced}
		if !g.sampledAt.IsZero() {
			view.SampledAt = g.sampledAt.UTC().Format(time.RFC3339)
		}
		if g.level != stateDiskLevelUnknown {
			available := g.available
			view.AvailableBytes = &available
			view.WarningBytes, view.CriticalBytes, view.RecoveryBytes = g.thresholds.Warning, g.thresholds.Critical, g.thresholds.Recovery
		}
		rows = append(rows, indexed{g.members[0].index, stateDiskSnapshotEntry{view: view, validUntil: g.validUntil}})
	}
	for _, member := range m.members {
		if member.group == nil && member.reason != stateDiskReasonAbsent && !(member.journal && member.reason == stateDiskReasonNotSampled) {
			rows = append(rows, indexed{member.index, stateDiskSnapshotEntry{view: stateDiskFileSystemView{Roles: []string{member.role}, Level: stateDiskLevelUnknown, Reason: member.reason}}})
		}
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].index < rows[j].index })
	entries := make([]stateDiskSnapshotEntry, 0, len(rows))
	for _, row := range rows {
		entries = append(entries, row.entry)
	}
	m.snapshot.Store(&entries)
}

func (m *stateDiskMonitor) status(now time.Time) *stateDiskView {
	if m == nil {
		return nil
	}
	view := &stateDiskView{IntervalSeconds: int(m.interval / time.Second), FileSystems: []stateDiskFileSystemView{}}
	for _, entry := range *m.snapshot.Load() {
		v := entry.view
		if v.Level != stateDiskLevelUnknown && now.After(entry.validUntil) {
			v = stateDiskFileSystemView{Roles: v.Roles, Level: stateDiskLevelUnknown, Reason: stateDiskReasonOverdue, SampledAt: v.SampledAt, AnnouncedLevel: v.AnnouncedLevel}
		}
		view.FileSystems = append(view.FileSystems, v)
	}
	return view
}
