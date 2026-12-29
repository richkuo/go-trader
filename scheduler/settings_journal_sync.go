package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"
	"time"

	"trading-scheduler/internal/egresspolicy"
)

const (
	settingsJournalSyncSuffix       = ".settings-journal.sock"
	settingsJournalSyncPathLimit    = 107
	settingsJournalSyncVersion      = 1
	settingsJournalSyncRequestLimit = 64 << 10
	settingsJournalSyncReplyLimit   = 4 << 20

	journalSyncConfirmed   = "confirmed"
	journalSyncUnconfirmed = "unconfirmed"
)

const (
	journalSyncNoEndpoint         = "no_endpoint"
	journalSyncEndpointDenied     = "endpoint_denied"
	journalSyncWrongPeer          = "wrong_peer"
	journalSyncRefused            = "refused"
	journalSyncLayoutMismatch     = "layout_mismatch"
	journalSyncReload             = "reload_in_progress"
	journalSyncBusy               = "busy"
	journalSyncQueueFull          = "queue_full"
	journalSyncDraining           = "draining"
	journalSyncTimeout            = "timeout"
	journalSyncBadReply           = "bad_reply"
	journalSyncWorkerFault        = "worker_fault"
	journalSyncRosterMismatch     = "roster_mismatch"
	journalSyncJournalNotCaptured = "journal_not_captured"
	journalSyncJournalMismatch    = "journal_mismatch"
	journalSyncBoundaryNotInCopy  = "boundary_not_in_copy"
	journalSyncOwnerIncomplete    = "owner_incomplete"

	journalSyncInputMissing       = "input_missing"
	journalSyncGapNotWritten      = "gap_not_written"
	journalSyncBoundaryNotWritten = "boundary_not_written"
)

var journalSyncCode = regexp.MustCompile(`^[a-z][a-z_]{0,47}$`)

type journalSyncOwner struct {
	Role        string `json:"role"`
	StorageID   string `json:"storage_strategy_id"`
	OwnerKey    string `json:"owner_key,omitempty"`
	BoundaryRun string `json:"boundary_run,omitempty"`
	BoundarySeq int64  `json:"boundary_seq,omitempty"`
	BoundaryAt  string `json:"boundary_at,omitempty"`
	Digest      string `json:"record_digest,omitempty"`
	NoCycle     bool   `json:"no_cycle,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type captureJournalSync struct {
	Status      string             `json:"status"`
	Reason      string             `json:"reason,omitempty"`
	RequestedAt string             `json:"requested_at"`
	CompletedAt string             `json:"completed_at"`
	RunID       string             `json:"run_id,omitempty"`
	Owners      []journalSyncOwner `json:"owners"`
}

type journalSyncFile struct {
	Role string `json:"role"`
	Dev  uint64 `json:"dev"`
	Ino  uint64 `json:"ino"`
}

type journalSyncRequest struct {
	Version int               `json:"version"`
	Files   []journalSyncFile `json:"files"`
}

type journalSyncReply struct {
	Version  int                `json:"version"`
	Reason   string             `json:"reason,omitempty"`
	RunID    string             `json:"run_id,omitempty"`
	Journals map[string]string  `json:"journals,omitempty"`
	Owners   []journalSyncOwner `json:"owners,omitempty"`
}

type settingsJournalCaptureTarget struct {
	ref      settingsJournalOwnerRef
	seq      int64
	boundary int64
}

type settingsJournalCaptureInput struct {
	ctx     context.Context
	targets []settingsJournalCaptureTarget
	reply   chan journalSyncReply
}

func settingsJournalSyncPath(layout storageLayout) string {
	spec, ok := layout.spec(storageRolePrimary)
	if !ok || spec.InMemory || spec.Canonical == "" {
		return ""
	}
	return spec.Canonical + settingsJournalSyncSuffix
}

func decodeJournalSync(r io.Reader, limit int64, out any) error {
	dec := json.NewDecoder(io.LimitReader(r, limit))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func refuseJournalSync(reason string) journalSyncReply {
	return journalSyncReply{Version: settingsJournalSyncVersion, Reason: reason}
}

func (w *settingsJournalWorker) handleCapture(in *settingsJournalCaptureInput) journalSyncReply {
	reply := journalSyncReply{Version: settingsJournalSyncVersion, RunID: w.j.runID, Journals: map[string]string{}}
	for _, t := range in.targets {
		if in.ctx.Err() != nil {
			return refuseJournalSync(journalSyncTimeout)
		}
		reply.Owners = append(reply.Owners, w.captureOwner(t))
	}
	for _, role := range w.j.order {
		if s := w.j.files[role].current(); s.available {
			reply.Journals[string(role)] = s.journalID
		}
	}
	return reply
}

func (w *settingsJournalWorker) captureOwner(t settingsJournalCaptureTarget) journalSyncOwner {
	out := journalSyncOwner{Role: string(t.ref.Role), StorageID: t.ref.StorageID}
	o := w.owners[t.ref.StrategyID]
	if o == nil || o.ref != t.ref || o.lastSeq < t.seq || o.dueSeq != t.boundary {
		out.Reason = journalSyncInputMissing
		return out
	}
	if o.tail != nil || o.pendingGap != nil {
		w.flushTail(o)
		w.flushGap(o)
		w.publish(o)
	}
	out.OwnerKey = o.ownerKey
	switch {
	case !o.bound || !o.file.isAvailable():
		out.Reason = settingsGapOwnerUnavailable
	case o.pendingGap != nil:
		out.Reason = journalSyncGapNotWritten
	case !o.dueAt.IsZero() && (o.lastSeal == nil || o.lastSeal.RunID != w.j.runID || o.lastSeal.BoundaryAt != formatTime(o.dueAt)):
		out.Reason = journalSyncBoundaryNotWritten
		if o.lastGap != nil {
			out.Reason = o.lastGap.Reason
		}
	default:
		out.NoCycle = o.dueAt.IsZero()
		if s := o.lastSeal; s != nil {
			out.BoundaryRun, out.BoundarySeq, out.BoundaryAt, out.Digest = s.RunID, s.BoundarySeq, s.BoundaryAt, s.RecordDigest
		}
	}
	return out
}

func (j *settingsJournal) enqueueCapture(ctx context.Context) (*settingsJournalCaptureInput, int64, string) {
	in := &settingsJournalCaptureInput{ctx: ctx, reply: make(chan journalSyncReply, 1)}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	if j.adopting {
		return nil, 0, journalSyncReload
	}
	for id, cur := range j.current {
		if !j.retired[id] {
			in.targets = append(in.targets, settingsJournalCaptureTarget{ref: cur.ref, seq: j.seq[id], boundary: j.boundaries[id]})
		}
	}
	sort.Slice(in.targets, func(a, b int) bool { return in.targets[a].ref.StrategyID < in.targets[b].ref.StrategyID })
	if !j.capturing.CompareAndSwap(false, true) {
		return nil, 0, journalSyncBusy
	}
	select {
	case j.queue <- settingsJournalInput{kind: settingsInputCapture, capture: in}:
		return in, j.generation, ""
	default:
		j.capturing.Store(false)
		return nil, 0, journalSyncQueueFull
	}
}

func (j *settingsJournal) captureSync(ctx context.Context) journalSyncReply {
	in, generation, reason := j.enqueueCapture(ctx)
	if reason != "" {
		return refuseJournalSync(reason)
	}
	var reply journalSyncReply
	select {
	case reply = <-in.reply:
	case <-ctx.Done():
	}
	switch {
	case j.life.Err() != nil:
		return refuseJournalSync(journalSyncDraining)
	case ctx.Err() != nil:
		return refuseJournalSync(journalSyncTimeout)
	case reply.Reason != "":
		return reply
	}
	j.cmu.Lock()
	defer j.cmu.Unlock()
	if j.adopting || j.generation != generation {
		return refuseJournalSync(journalSyncReload)
	}
	return reply
}

func (j *settingsJournal) serveCaptureSync() {
	if !j.active() || ledgerCaptureConfinementAvailable() != nil {
		return
	}
	path := settingsJournalSyncPath(j.store.Layout())
	if path == "" {
		return
	}
	ln, err := listenJournalSync(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[settings-journal] WARN: capture requests are off (%v); a ledger capture can miss the newest cycles and trading is unaffected\n", err)
		return
	}
	j.endpoint = ln
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				if j.life.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				select {
				case <-j.life.Done():
				case <-time.After(time.Second):
				}
				continue
			}
			j.answerCapture(conn)
		}
	}()
}

func listenJournalSync(path string) (net.Listener, error) {
	if len(path) > settingsJournalSyncPathLimit {
		return nil, fmt.Errorf("the socket path %s has %d bytes, the limit is %d", path, len(path), settingsJournalSyncPathLimit)
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode().Type() != fs.ModeSocket:
		return nil, fmt.Errorf("%s exists and is not a socket", path)
	case err == nil:
		err = os.Remove(path)
	case errors.Is(err, fs.ErrNotExist):
		err = nil
	}
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

func (j *settingsJournal) answerCapture(conn net.Conn) {
	defer conn.Close()
	ctx, cancel := context.WithTimeout(j.life, settingsJournalSyncTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	reply := refuseJournalSync(journalSyncRefused)
	var req journalSyncRequest
	if peer, err := egresspolicy.PeerCredentials(conn); err == nil && (peer.UID == 0 || peer.UID == os.Geteuid()) {
		if err := decodeJournalSync(conn, settingsJournalSyncRequestLimit, &req); err == nil && req.Version == settingsJournalSyncVersion {
			reply.Reason = journalSyncLayoutMismatch
			if j.ownsCaptureLayout(req.Files) {
				reply = j.captureSync(ctx)
			}
		}
	}
	json.NewEncoder(conn).Encode(reply)
}

func (j *settingsJournal) ownsCaptureLayout(files []journalSyncFile) bool {
	own := j.store.Layout().Files
	if len(files) != len(own) {
		return false
	}
	byRole := make(map[string]journalSyncFile, len(files))
	for _, f := range files {
		byRole[f.Role] = f
	}
	for _, spec := range own {
		info, err := os.Lstat(spec.Canonical)
		if err != nil {
			return false
		}
		stamp, err := ledgerStampOf(info)
		if err != nil || byRole[string(spec.Role)] != (journalSyncFile{Role: string(spec.Role), Dev: stamp.Dev, Ino: stamp.Ino}) {
			return false
		}
	}
	return true
}

func (s *captureJournalSync) request(layout storageLayout, sources []captureSourceFile) map[string]string {
	s.Status, s.RequestedAt = journalSyncUnconfirmed, formatLedgerTimestamp(time.Now())
	reply, err := callJournalSync(settingsJournalSyncPath(layout), sources)
	if err != nil {
		reply = journalSyncReply{Reason: journalSyncFailure(err)}
	}
	s.CompletedAt = formatLedgerTimestamp(time.Now())
	s.Reason, s.RunID = reply.Reason, reply.RunID
	s.Owners = append([]journalSyncOwner{}, reply.Owners...)
	return reply.Journals
}

type journalSyncError string

func (e journalSyncError) Error() string { return string(e) }

func journalSyncFailure(err error) string {
	var code journalSyncError
	var netErr net.Error
	switch {
	case errors.As(err, &code):
		return string(code)
	case errors.Is(err, os.ErrDeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return journalSyncTimeout
	}
	return journalSyncBadReply
}

func callJournalSync(path string, sources []captureSourceFile) (reply journalSyncReply, err error) {
	if path == "" || len(path) > settingsJournalSyncPathLimit {
		return reply, journalSyncError(journalSyncNoEndpoint)
	}
	deadline := time.Now().Add(settingsJournalSyncTimeout)
	conn, err := (&net.Dialer{Deadline: deadline}).Dial("unix", path)
	switch {
	case errors.Is(err, fs.ErrPermission):
		return reply, journalSyncError(journalSyncEndpointDenied)
	case errors.Is(err, syscall.EAGAIN):
		return reply, journalSyncError(journalSyncBusy)
	case err != nil:
		return reply, journalSyncError(journalSyncNoEndpoint)
	}
	defer conn.Close()
	conn.SetDeadline(deadline)
	peer, err := egresspolicy.PeerCredentials(conn)
	if err != nil {
		return reply, journalSyncError(journalSyncWrongPeer)
	}
	req := journalSyncRequest{Version: settingsJournalSyncVersion}
	for _, src := range sources {
		if src.Spec.Role == storageRolePrimary {
			owner, err := settingsJournalStateAccount(src.Spec.Canonical)
			if err != nil || peer.UID != 0 && peer.UID != owner.uid {
				return reply, journalSyncError(journalSyncWrongPeer)
			}
		}
		req.Files = append(req.Files, journalSyncFile{Role: string(src.Spec.Role), Dev: src.Stamp.Dev, Ino: src.Stamp.Ino})
	}
	json.NewEncoder(conn).Encode(req)
	if err := decodeJournalSync(conn, settingsJournalSyncReplyLimit, &reply); err != nil {
		return journalSyncReply{}, err
	}
	valid := reply.Version == settingsJournalSyncVersion && (reply.RunID != "" || reply.Reason != "")
	valid = valid && (reply.Reason == "" || journalSyncCode.MatchString(reply.Reason))
	for _, o := range reply.Owners {
		valid = valid && (o.Reason == "" || journalSyncCode.MatchString(o.Reason))
	}
	if !valid {
		return journalSyncReply{}, journalSyncError(journalSyncBadReply)
	}
	return reply, nil
}

func (s *captureJournalSync) confirm(dir string, ident storageIdentityMap, files []captureManifestFile, journals map[string]string) {
	if s.Reason != "" {
		return
	}
	s.Reason = s.unproven(dir, ident, files, journals)
	if s.Reason == "" {
		s.Status = journalSyncConfirmed
	}
}

func (s *captureJournalSync) unproven(dir string, ident storageIdentityMap, files []captureManifestFile, journals map[string]string) string {
	seen := make(map[storageKey]bool, len(s.Owners))
	for _, o := range s.Owners {
		key := storageKey{Role: storageRole(o.Role), ID: o.StorageID}
		if _, ok := ident.storeToProc[key]; !ok || seen[key] {
			return journalSyncRosterMismatch
		}
		seen[key] = true
	}
	if len(seen) != len(ident.storeToProc) {
		return journalSyncRosterMismatch
	}
	for _, o := range s.Owners {
		if o.Reason != "" {
			return journalSyncOwnerIncomplete
		}
	}
	for _, f := range files {
		if j := f.Journal; j.Status != captureJournalCaptured || !j.Pair.Accepted {
			return journalSyncJournalNotCaptured
		} else if j.JournalID == "" || j.JournalID != journals[f.SourceRole] {
			return journalSyncJournalMismatch
		}
		if !s.boundariesInCopy(filepath.Join(dir, filepath.FromSlash(f.Journal.RelativePath)), f.SourceRole) {
			return journalSyncBoundaryNotInCopy
		}
	}
	return ""
}

func (s *captureJournalSync) boundariesInCopy(path, role string) bool {
	db, err := openCaptureCopy(path)
	if err != nil {
		return false
	}
	defer db.Close()
	found := true
	for i := range s.Owners {
		o := &s.Owners[i]
		if o.Role != role || o.NoCycle && o.BoundaryRun == "" {
			continue
		}
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM settings_journal_boundaries b JOIN settings_journal_owners w ON w.owner_key = b.owner_key
			WHERE b.owner_key = ? AND b.run_id = ? AND b.boundary_seq = ? AND b.boundary_at = ? AND b.record_digest = ? AND w.storage_strategy_id = ?`,
			o.OwnerKey, o.BoundaryRun, o.BoundarySeq, o.BoundaryAt, o.Digest, o.StorageID).Scan(&n)
		if err != nil || n != 1 {
			o.Reason, found = journalSyncBoundaryNotInCopy, false
		}
	}
	return found
}

func (s *captureJournalSync) validate(files []captureManifestFile) error {
	if s == nil {
		return fmt.Errorf("manifest records no settings journal sync result")
	}
	for _, at := range []string{s.RequestedAt, s.CompletedAt} {
		if _, err := parseLedgerTimestamp(at); err != nil {
			return fmt.Errorf("manifest settings journal sync time: %v", err)
		}
	}
	switch s.Status {
	case journalSyncUnconfirmed:
		if s.Reason == "" {
			return fmt.Errorf("manifest gives no reason for the unconfirmed settings journal sync")
		}
	case journalSyncConfirmed:
		if s.Reason != "" || s.RunID == "" {
			return fmt.Errorf("manifest confirms the settings journal sync with reason %q and run %q", s.Reason, s.RunID)
		}
		for _, o := range s.Owners {
			if o.Reason != "" {
				return fmt.Errorf("manifest confirms the settings journal sync, and owner %s/%s has reason %q", o.Role, o.StorageID, o.Reason)
			}
		}
		for _, f := range files {
			if f.Journal.Status != captureJournalCaptured || !f.Journal.Pair.Accepted {
				return fmt.Errorf("manifest confirms the settings journal sync, and the %s journal copy is not proven", f.SourceRole)
			}
		}
	default:
		return fmt.Errorf("manifest settings journal sync status %q is unknown", s.Status)
	}
	return nil
}
