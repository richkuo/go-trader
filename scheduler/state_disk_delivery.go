package main

import (
	"context"
	"fmt"
	"time"

	"trading-scheduler/internal/notifybroker"
)

const stateDiskKindRecovery = "recovery"

type stateDiskNotice struct {
	group     *stateDiskGroup
	label     string
	kind      string
	episode   uint64
	content   string
	overdueAt time.Time
	overdue   bool
}

type stateDiskSendResult struct {
	lane     *stateDiskLane
	notice   *stateDiskNotice
	response notifybroker.SendOnceResponse
}

type stateDiskLane struct {
	dest      ownerDMDestination
	active    *stateDiskNotice
	pending   []*stateDiskNotice
	confirmed map[*stateDiskGroup]uint64
	deferred  map[*stateDiskGroup]*stateDiskNotice
}

func (l *stateDiskLane) takePending(g *stateDiskGroup) *stateDiskNotice {
	for i, n := range l.pending {
		if n.group == g {
			l.pending = append(l.pending[:i], l.pending[i+1:]...)
			return n
		}
	}
	return nil
}

func formatStateDiskBytes(n uint64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.2f GiB (%d bytes)", float64(n)/(1<<30), n)
	}
	return fmt.Sprintf("%.1f MiB (%d bytes)", float64(n)/(1<<20), n)
}

func (m *stateDiskMonitor) announce(g *stateDiskGroup) {
	title, name, threshold := "WARNING", stateDiskLevelWarning, g.thresholds.Warning
	if g.announced == stateDiskLevelCritical {
		title, name, threshold = "CRITICAL", stateDiskLevelCritical, g.thresholds.Critical
	}
	m.enqueue(&stateDiskNotice{group: g, label: g.label(), kind: g.announced, episode: g.episode, content: fmt.Sprintf(
		"**STATE DISK SPACE %s** %s available. The %s level is %s. A full disk makes state saves fail. State files on this file system: %s.",
		title, formatStateDiskBytes(g.available), name, formatStateDiskBytes(threshold), g.label())})
}

func (m *stateDiskMonitor) announceRecovery(g *stateDiskGroup) {
	m.enqueue(&stateDiskNotice{group: g, label: g.label(), kind: stateDiskKindRecovery, episode: g.episode, content: fmt.Sprintf(
		"**STATE DISK SPACE RECOVERED** %s available. The recovery level is %s. State files on this file system: %s.",
		formatStateDiskBytes(g.available), formatStateDiskBytes(g.thresholds.Recovery), g.label())})
}

func (m *stateDiskMonitor) enqueue(n *stateDiskNotice) {
	if len(m.lanes) == 0 {
		m.logf("%s: the %s notice has no owner destination", n.label, n.kind)
		return
	}
	for _, l := range m.lanes {
		if old := l.takePending(n.group); old != nil {
			m.logf("%s: the %s notice to the %s owner was not sent; a newer %s notice replaced it", old.label, old.kind, l.dest.Service, n.kind)
		}
		if n.kind == stateDiskKindRecovery && l.confirmed[n.group] != n.episode {
			if l.active != nil && l.active.group == n.group && l.active.episode == n.episode {
				l.deferred[n.group] = n
			}
			continue
		}
		queued := *n
		l.pending = append(l.pending, &queued)
	}
}

func (m *stateDiskMonitor) serviceLanes(ctx context.Context, now time.Time) {
	for _, l := range m.lanes {
		if l.active != nil {
			if !l.active.overdue && !now.Before(l.active.overdueAt) {
				l.active.overdue = true
				m.logf("%s: the %s notice to the %s owner is still outstanding after %s", l.active.label, l.active.kind, l.dest.Service, m.sendBound)
			}
			continue
		}
		if len(l.pending) == 0 {
			continue
		}
		n := l.pending[0]
		l.pending = l.pending[1:]
		n.overdueAt = now.Add(m.sendBound + m.sendBound/10)
		l.active = n
		lane, content, bound := l, n.content, m.sendBound
		go func() {
			sendCtx, cancel := context.WithTimeout(ctx, bound)
			defer cancel()
			m.sends <- stateDiskSendResult{lane: lane, notice: n, response: lane.dest.sendOnce(sendCtx, content)}
		}()
	}
}

func (m *stateDiskMonitor) finishSend(r stateDiskSendResult) {
	l, n := r.lane, r.notice
	l.active = nil
	delivered := r.response.Outcome == notifybroker.SendOutcomeDelivered
	if !delivered {
		m.logf("%s: the %s notice to the %s owner has outcome %s and is not sent again: %s", n.label, n.kind, l.dest.Service, r.response.Outcome, r.response.Detail)
	}
	if n.kind == stateDiskKindRecovery {
		return
	}
	if delivered {
		l.confirmed[n.group] = n.episode
	}
	recovery := l.deferred[n.group]
	if recovery == nil {
		return
	}
	delete(l.deferred, n.group)
	if !delivered {
		return
	}
	for _, p := range l.pending {
		if p.group == n.group {
			m.logf("%s: the %s notice to the %s owner was not sent; a newer %s notice replaced it", recovery.label, recovery.kind, l.dest.Service, p.kind)
			return
		}
	}
	queued := *recovery
	l.pending = append(l.pending, &queued)
}
