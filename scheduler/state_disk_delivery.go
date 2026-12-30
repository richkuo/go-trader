package main

import (
	"fmt"
	"slices"
	"sync/atomic"

	"trading-scheduler/internal/notifybroker"
)

const stateDiskKindRecovery = "recovery"

type stateDiskNotice struct {
	group   *stateDiskGroup
	label   string
	kind    string
	episode uint64
	content string
}

type stateDiskSend struct {
	notice *stateDiskNotice
	result atomic.Pointer[alertResult]
}

type stateDiskRecipient struct {
	route       alertRoute
	outstanding []*stateDiskSend
	confirmed   map[*stateDiskGroup]uint64
	deferred    map[*stateDiskGroup]*stateDiskNotice
}

func newStateDiskRecipient(route alertRoute) *stateDiskRecipient {
	return &stateDiskRecipient{route: route, confirmed: map[*stateDiskGroup]uint64{}, deferred: map[*stateDiskGroup]*stateDiskNotice{}}
}

func (r *stateDiskRecipient) takeNewest(g *stateDiskGroup) *stateDiskNotice {
	for i, s := range slices.Backward(r.outstanding) {
		if s.notice.group == g {
			r.outstanding = slices.Delete(r.outstanding, i, i+1)
			return s.notice
		}
	}
	return nil
}

func (r *stateDiskRecipient) awaitsLowSpace(g *stateDiskGroup, episode uint64) bool {
	return slices.ContainsFunc(r.outstanding, func(s *stateDiskSend) bool {
		return s.notice.group == g && s.notice.episode == episode && s.notice.kind != stateDiskKindRecovery
	})
}

func (r *stateDiskRecipient) laterThan(n *stateDiskNotice) *stateDiskNotice {
	for _, s := range r.outstanding {
		if s.notice.group == n.group && s.notice.episode > n.episode {
			return s.notice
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
	if len(m.recipients) == 0 {
		m.logf("%s: the %s notice has no owner destination", n.label, n.kind)
		return
	}
	for _, r := range m.recipients {
		if n.kind == stateDiskKindRecovery {
			m.recover(r, n)
			continue
		}
		m.submit(r, n)
	}
}

func (m *stateDiskMonitor) recover(r *stateDiskRecipient, n *stateDiskNotice) {
	if m.delivery.cancelPending(alertFeatureDisk, r.route, n.group.replaceKey()) {
		m.logReplaced(r, r.takeNewest(n.group), n.kind)
	}
	switch {
	case r.confirmed[n.group] == n.episode:
		m.submit(r, n)
	case r.awaitsLowSpace(n.group, n.episode):
		r.deferred[n.group] = n
	}
}

func (m *stateDiskMonitor) submit(r *stateDiskRecipient, n *stateDiskNotice) {
	send := &stateDiskSend{notice: n}
	admission := m.delivery.submit(alertRequest{Feature: alertFeatureDisk, Route: r.route, Content: n.content, ReplaceKey: n.group.replaceKey(),
		OnResult: func(res alertResult) {
			send.result.Store(&res)
			select {
			case m.wake <- struct{}{}:
			default:
			}
		}})
	if admission.State != alertAccepted {
		m.logf("%s: the %s notice to the %s owner was not sent; the delivery service is stopping", n.label, n.kind, r.route.Service)
		return
	}
	if admission.Replaced {
		m.logReplaced(r, r.takeNewest(n.group), n.kind)
	}
	r.outstanding = append(r.outstanding, send)
}

func (m *stateDiskMonitor) logReplaced(r *stateDiskRecipient, old *stateDiskNotice, kind string) {
	if old != nil {
		m.logf("%s: the %s notice to the %s owner was not sent; a newer %s notice replaced it", old.label, old.kind, r.route.Service, kind)
	}
}

func (m *stateDiskMonitor) finishSends() {
	for _, r := range m.recipients {
		for i := 0; i < len(r.outstanding); {
			send := r.outstanding[i]
			res := send.result.Load()
			if res == nil {
				i++
				continue
			}
			r.outstanding = slices.Delete(r.outstanding, i, i+1)
			m.finishSend(r, send.notice, *res)
		}
	}
}

func (m *stateDiskMonitor) finishSend(r *stateDiskRecipient, n *stateDiskNotice, res alertResult) {
	delivered := res.Outcome == notifybroker.SendOutcomeDelivered
	if !delivered {
		m.logf("%s: the %s notice to the %s owner has outcome %s and is not sent again: %s", n.label, n.kind, r.route.Service, res.Outcome, res.Detail)
	}
	if n.kind == stateDiskKindRecovery {
		return
	}
	if delivered {
		r.confirmed[n.group] = n.episode
	}
	recovery := r.deferred[n.group]
	if recovery == nil || recovery.episode != n.episode || (!delivered && r.awaitsLowSpace(n.group, n.episode)) {
		return
	}
	delete(r.deferred, n.group)
	if !delivered {
		return
	}
	if later := r.laterThan(recovery); later != nil {
		m.logReplaced(r, recovery, later.kind)
		return
	}
	m.submit(r, recovery)
}
