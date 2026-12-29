package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	captureJournalCaptured    = "captured"
	captureJournalUnavailable = "unavailable"
	captureJournalEmbedded    = "embedded"
	captureJournalAbsent      = "absent"
)

type captureJournalPair struct {
	Accepted bool   `json:"accepted"`
	Relation string `json:"relation,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
}

type captureManifestJournal struct {
	Status              string                 `json:"status"`
	Reason              string                 `json:"reason,omitempty"`
	Detail              string                 `json:"detail,omitempty"`
	SourceCanonicalPath string                 `json:"source_canonical_path,omitempty"`
	RelativePath        string                 `json:"relative_path,omitempty"`
	SHA256              string                 `json:"sha256,omitempty"`
	Size                int64                  `json:"size,omitempty"`
	CaptureStartedAt    string                 `json:"capture_started_at,omitempty"`
	CaptureCompletedAt  string                 `json:"capture_completed_at,omitempty"`
	IntegrityCheck      string                 `json:"integrity_check,omitempty"`
	JournalMode         string                 `json:"journal_mode,omitempty"`
	StateID             string                 `json:"state_id,omitempty"`
	JournalID           string                 `json:"journal_id,omitempty"`
	FileID              string                 `json:"file_id,omitempty"`
	Newest              *settingsJournalPoint  `json:"newest_point,omitempty"`
	Acknowledged        *settingsJournalPoint  `json:"acknowledged_point,omitempty"`
	Link                []settingsJournalPoint `json:"link_points,omitempty"`
	Pair                *captureJournalPair    `json:"pair,omitempty"`
}

type captureWorkerJournal struct {
	Source string `json:"source"`
	Dev    uint64 `json:"dev"`
	Ino    uint64 `json:"ino"`
	Dest   string `json:"dest"`
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func planCaptureJournal(layout storageLayout, role storageRole, dest string) *captureWorkerJournal {
	specs := layout.journalFiles()
	out := &captureWorkerJournal{}
	for _, s := range specs {
		if s.Role == role {
			out.Source = s.Path
		}
	}
	exists, stamp, err := checkSettingsJournalPath(specs, role)
	if err != nil {
		var u *settingsJournalUnavailable
		errors.As(classifySettingsJournalError(err), &u)
		out.Reason, out.Detail = u.Code, u.Detail
		return out
	}
	if exists {
		out.Dev, out.Ino, out.Dest = stamp.Dev, stamp.Ino, dest
	}
	return out
}

func openCaptureCopy(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&cache=private"}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func captureJournalVacuumInto(role, src, dst string) (out captureManifestJournal, err error) {
	ctx := context.Background()
	out = captureManifestJournal{Status: captureJournalCaptured, CaptureStartedAt: formatLedgerTimestamp(time.Now())}
	defer func() {
		if err != nil {
			removeCaptureDestination(dst)
		}
	}()
	if _, err := os.Lstat(dst); !errors.Is(err, fs.ErrNotExist) {
		return out, fmt.Errorf("%s journal destination %q is not free (%v)", role, dst, err)
	}
	db, err := sql.Open("sqlite", captureSourceDSN(src))
	if err != nil {
		return out, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return out, err
	}
	defer conn.Close()
	for _, p := range []string{"PRAGMA busy_timeout=5000", "PRAGMA temp_store=MEMORY"} {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			return out, err
		}
	}
	if _, err := conn.ExecContext(ctx, "VACUUM INTO ?", dst); err != nil {
		return out, fmt.Errorf("%s journal VACUUM INTO: %w", role, err)
	}
	copied, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: dst, RawQuery: "mode=rw&cache=private"}).String())
	if err != nil {
		return out, err
	}
	defer copied.Close()
	copied.SetMaxOpenConns(1)
	var mode, check string
	if err := copied.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return out, err
	}
	if err := copied.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&check); err != nil {
		return out, err
	}
	out.JournalMode, out.IntegrityCheck = strings.ToLower(mode), check
	if out.JournalMode != "delete" || check != "ok" {
		return out, journalUnavailable(journalReasonDamaged, "the journal copy has mode %q and integrity %q", mode, check)
	}
	if err := copied.Close(); err != nil {
		return out, err
	}
	out.CaptureCompletedAt = formatLedgerTimestamp(time.Now())
	return out, nil
}

func captureJournalUnavailableOutcome(err error) captureManifestJournal {
	var u *settingsJournalUnavailable
	errors.As(classifySettingsJournalError(err), &u)
	return captureManifestJournal{Status: captureJournalUnavailable, Reason: u.Code, Detail: u.Detail}
}

func bindCaptureJournal(plan *captureWorkerJournal, stateCopy string, out captureManifestJournal) (captureManifestJournal, error) {
	ctx := context.Background()
	state, err := openCaptureCopy(stateCopy)
	if err != nil {
		return out, err
	}
	defer state.Close()
	if out.Status == captureJournalUnavailable {
		return out, nil
	}
	if out.Status == "" {
		side, err := loadSettingsJournalStateSide(ctx, state, nil)
		if err != nil {
			return out, err
		}
		if side.Present {
			res := decideSettingsJournalPair(side, settingsJournalJournalSide{})
			return captureManifestJournal{Status: captureJournalUnavailable, Reason: res.Reason, Detail: res.Detail, StateID: side.StateID, JournalID: side.JournalID}, nil
		}
		meta, err := readEmbeddedSettingsJournalMeta(ctx, state)
		if err != nil {
			return out, err
		}
		if len(meta) == 0 {
			return captureManifestJournal{Status: captureJournalAbsent}, nil
		}
		return captureManifestJournal{Status: captureJournalEmbedded, FileID: meta["file_id"]}, nil
	}
	journal, err := openCaptureCopy(plan.Dest)
	if err != nil {
		return out, err
	}
	defer journal.Close()
	link := func(ctx context.Context, after, through int64) ([]settingsJournalPoint, error) {
		src, err := sql.Open("sqlite", captureSourceDSN(plan.Source))
		if err != nil {
			return nil, err
		}
		defer src.Close()
		out.Link, err = readSettingsJournalPoints(ctx, src, after, through)
		return out.Link, err
	}
	view, err := resolveSettingsJournalPair(ctx, state, journal, link)
	if err != nil {
		var read *settingsJournalStateReadError
		if errors.As(err, &read) {
			return out, err
		}
		journal.Close()
		removeCaptureDestination(plan.Dest)
		return captureJournalUnavailableOutcome(err), nil
	}
	out.SourceCanonicalPath = plan.Source
	out.StateID, out.JournalID, out.FileID = view.Journal.StateID, view.Journal.JournalID, view.Journal.FileID
	out.Newest, out.Acknowledged = view.Journal.Newest, view.State.Ack
	out.Pair = &captureJournalPair{Accepted: view.Result.Accepted, Relation: view.Result.Relation, Reason: view.Result.Reason, Detail: view.Result.Detail}
	return out, nil
}

func (j *captureManifestJournal) validate(role string) error {
	if j == nil {
		return fmt.Errorf("manifest records no journal entry for %s", role)
	}
	switch j.Status {
	case captureJournalUnavailable:
		if j.Reason == "" {
			return fmt.Errorf("manifest gives no reason for the unavailable %s journal", role)
		}
	case captureJournalEmbedded, captureJournalAbsent:
	case captureJournalCaptured:
		if !isLowerHexSHA256(j.SHA256) || !filepath.IsAbs(j.SourceCanonicalPath) || j.Pair == nil {
			return fmt.Errorf("manifest journal entry for %s is incomplete", role)
		}
		if j.IntegrityCheck != "ok" || j.JournalMode != "delete" {
			return fmt.Errorf("manifest records the %s journal as integrity %q, journal mode %q", role, j.IntegrityCheck, j.JournalMode)
		}
		for _, at := range []string{j.CaptureStartedAt, j.CaptureCompletedAt} {
			if _, err := parseLedgerTimestamp(at); err != nil {
				return fmt.Errorf("manifest journal capture time for %s: %v", role, err)
			}
		}
		return nil
	default:
		return fmt.Errorf("manifest journal status %q for %s is unknown", j.Status, role)
	}
	if j.RelativePath != "" {
		return fmt.Errorf("manifest names a journal copy for %s with status %q", role, j.Status)
	}
	return nil
}

func (v *verifiedLedgerSnapshot) journalCopies() map[storageRole]ledgerJournalCopy {
	if v.Manifest.ManifestVersion < captureManifestCompanion {
		return nil
	}
	out := make(map[storageRole]ledgerJournalCopy, len(v.Manifest.Files))
	for _, f := range v.Manifest.Files {
		j := f.Journal
		c := ledgerJournalCopy{Status: j.Status, Reason: j.Reason, Detail: j.Detail, Link: j.Link}
		if j.Status == captureJournalCaptured {
			c.Path = filepath.Join(v.Dir, filepath.FromSlash(j.RelativePath))
		}
		out[storageRole(f.SourceRole)] = c
	}
	return out
}
