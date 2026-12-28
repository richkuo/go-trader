package main

import (
	"context"
	"sync"
)

const (
	journalReasonAnchorBusy      = "anchor_busy"
	journalReasonAnchorCancelled = "anchor_cancelled"
)

type settingsJournalAnchorResult struct {
	cash *float64
	cut  *settingsJournalLedgerCut
	why  string
}

type settingsJournalAnchorJob struct {
	role        storageRole
	view        *settingsJournalPinnedView
	dataVersion int64
	storageIDs  []string
	cutoff      string
	ctx         context.Context
	cancel      context.CancelFunc
	done        chan struct{}
	results     map[string]settingsJournalAnchorResult
}

func (a *settingsJournalAnchorJob) abandon() {
	if a == nil {
		return
	}
	a.cancel()
	a.view.release()
}

func (a *settingsJournalAnchorJob) result(storageID string) settingsJournalAnchorResult {
	<-a.done
	if r, ok := a.results[storageID]; ok {
		return r
	}
	return settingsJournalAnchorResult{why: "no_pinned_view"}
}

func (a *settingsJournalAnchorJob) run() {
	defer close(a.done)
	defer a.view.release()
	defer a.cancel()
	for _, id := range a.storageIDs {
		if a.ctx.Err() != nil {
			a.results[id] = settingsJournalAnchorResult{why: journalReasonAnchorCancelled}
			continue
		}
		cash, cut, why := anchorFromView(a.ctx, a.view, id, a.cutoff)
		if why != "" && a.ctx.Err() != nil {
			why = journalReasonAnchorCancelled
		}
		a.results[id] = settingsJournalAnchorResult{cash: cash, cut: cut, why: why}
	}
}

type settingsJournalAnchors struct {
	life    context.Context
	jobs    chan *settingsJournalAnchorJob
	mu      sync.Mutex
	pending map[storageRole]bool
}

func newSettingsJournalAnchors(life context.Context, files int) *settingsJournalAnchors {
	return &settingsJournalAnchors{life: life, jobs: make(chan *settingsJournalAnchorJob, files+1), pending: make(map[storageRole]bool)}
}

func (a *settingsJournalAnchors) submit(role storageRole, view *settingsJournalPinnedView, storageIDs []string, cutoff string) (*settingsJournalAnchorJob, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.life.Err() != nil {
		view.release()
		return nil, journalReasonAnchorCancelled
	}
	if a.pending[role] {
		view.release()
		return nil, journalReasonAnchorBusy
	}
	ctx, cancel := context.WithCancel(a.life)
	job := &settingsJournalAnchorJob{role: role, view: view, dataVersion: view.dataVersion, storageIDs: storageIDs, cutoff: cutoff,
		ctx: ctx, cancel: cancel, done: make(chan struct{}), results: make(map[string]settingsJournalAnchorResult, len(storageIDs))}
	select {
	case a.jobs <- job:
		a.pending[role] = true
		return job, ""
	default:
		cancel()
		view.release()
		return nil, journalReasonAnchorBusy
	}
}

func (a *settingsJournalAnchors) finish(job *settingsJournalAnchorJob) {
	job.run()
	a.mu.Lock()
	delete(a.pending, job.role)
	a.mu.Unlock()
}

func (a *settingsJournalAnchors) loop() {
	for {
		select {
		case job := <-a.jobs:
			a.finish(job)
		case <-a.life.Done():
			a.mu.Lock()
			for {
				select {
				case job := <-a.jobs:
					job.run()
					continue
				default:
				}
				break
			}
			a.mu.Unlock()
			return
		}
	}
}
