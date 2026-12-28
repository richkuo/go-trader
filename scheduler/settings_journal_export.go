package main

import "time"

var settingsJournalNow = func() time.Time { return time.Now().UTC() }

const (
	ledgerJournalReasonAbsent       = "journal_absent"
	ledgerJournalReasonNotRunning   = "journal_not_running"
	ledgerJournalReasonIncomplete   = "journal_incomplete"
	ledgerJournalReasonOwnerUnbound = "owner_unbound"
	ledgerJournalReasonNoSeal       = "no_sealed_boundary"
)

type settingsJournalExportToken struct {
	Running         bool
	RunID           string
	Generation      int64
	AdoptionPending bool
	OwnerKey        string
}

type settingsJournalCandidate struct {
	Token         settingsJournalExportToken
	StrategyID    string
	Role          string
	FileID        string
	FileAvailable bool
	FileReason    string
	FileCode      string
	Unavailable   string
	LastSealed    *settingsJournalSealView
}

func (j *settingsJournal) exportCandidate(id string) settingsJournalCandidate {
	out := settingsJournalCandidate{StrategyID: id}
	if j == nil || !j.active() {
		out.Unavailable = ledgerJournalReasonNotRunning
		return out
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.vmu.Lock()
	defer j.vmu.Unlock()
	out.Token = settingsJournalExportToken{Running: true, RunID: j.runID, Generation: j.generation, AdoptionPending: j.adopting}
	v, ok := j.view[id]
	if !ok {
		out.Unavailable = ledgerJournalReasonOwnerUnbound
		return out
	}
	out.Token.OwnerKey = v.OwnerKey
	out.Role = v.Role
	if jf := j.files[storageRole(v.Role)]; jf != nil {
		cur := jf.current()
		out.FileID = cur.fileID
		out.FileAvailable, out.FileReason, out.FileCode = cur.available, cur.why(), cur.reason
		if why := jf.blocked.Load(); cur.available && why != nil {
			out.FileAvailable, out.FileReason, out.FileCode = false, why.Error(), why.Code
		}
	}
	if v.OwnerKey == "" {
		out.Unavailable = ledgerJournalReasonOwnerUnbound
		return out
	}
	if v.LastSealed != nil {
		seal := *v.LastSealed
		out.LastSealed = &seal
	}
	return out
}

func (j *settingsJournal) exportToken(id string) settingsJournalExportToken {
	if j == nil || !j.active() {
		return settingsJournalExportToken{}
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	j.vmu.Lock()
	defer j.vmu.Unlock()
	tok := settingsJournalExportToken{Running: true, RunID: j.runID, Generation: j.generation, AdoptionPending: j.adopting}
	if v, ok := j.view[id]; ok {
		tok.OwnerKey = v.OwnerKey
	}
	return tok
}
