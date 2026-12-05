package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const diMomentumReachSchemaVersion = "1"

var errDIMomentumReachOff = errors.New("reach snapshots are off for this state file until restart")

var diMomentumReachSchemaDDL = []string{
	`CREATE TABLE IF NOT EXISTS di_momentum_reach_snapshots (
    event_id TEXT PRIMARY KEY,
    activation_id TEXT NOT NULL,
    scope TEXT NOT NULL,
    source TEXT NOT NULL,
    strategy_id TEXT NOT NULL,
    position_id TEXT NOT NULL,
    profile TEXT NOT NULL,
    definition_digest TEXT NOT NULL,
    snapshot_version INTEGER NOT NULL,
    artifact_sha256 TEXT NOT NULL,
    artifact_expires_at_ms INTEGER NOT NULL,
    measurement_version TEXT NOT NULL,
    measurement_sha256 TEXT NOT NULL,
    bar_open_ms INTEGER NOT NULL,
    boundary_ms INTEGER NOT NULL,
    anchor_close REAL NOT NULL,
    atr REAL NOT NULL,
    direction TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    payload_sha256 TEXT NOT NULL,
    run_id TEXT NOT NULL,
    created_at TEXT NOT NULL
)`,
	`CREATE INDEX IF NOT EXISTS idx_di_momentum_reach_activation ON di_momentum_reach_snapshots(activation_id)`,
}

type diMomentumReachBinding struct {
	ActivationID string
	Scope        string
	Source       string
	StrategyID   string
	PositionID   string
	Profile      string
	Digest       string
}

func (s *diMomentumStore) ensureReachSchema(ctx context.Context, tx *sql.Tx) error {
	if s.fault != nil {
		if err := s.fault("reach_schema"); err != nil {
			return err
		}
	}
	for _, stmt := range diMomentumReachSchemaDDL {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO di_momentum_meta (key, value) VALUES ('reach_schema_version', ?)`, diMomentumReachSchemaVersion); err != nil {
		return err
	}
	var version string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM di_momentum_meta WHERE key = 'reach_schema_version'`).Scan(&version); err != nil {
		return err
	}
	if version != diMomentumReachSchemaVersion {
		return fmt.Errorf("reach schema version %q is not %q", version, diMomentumReachSchemaVersion)
	}
	return nil
}

func (s *diMomentumStore) reachOff(role storageRole, fs *diMomentumFileState, reason string) {
	if fs.reachOff {
		return
	}
	fs.reachOff = true
	fmt.Printf("[di-momentum] WARN: reach snapshot schema for the %s state file is unavailable (%s); warnings there stay base-only until restart (trading unaffected)\n", role, reason)
}

func (s *diMomentumStore) saveReachSnapshot(ctx context.Context, tx *sql.Tx, role storageRole, fs *diMomentumFileState, b diMomentumReachBinding,
	ev *diMomentumEventRecord, draft *diMomentumReachSnapshot) (*diMomentumReachSnapshot, error) {
	if fs.reachOff {
		return nil, errDIMomentumReachOff
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT di_momentum_reach`); err != nil {
		return nil, err
	}
	snap := draft.clone()
	snap.EventID = ev.ID
	enriched := diMomentumEnrichedMessage(ev.Message, snap)
	err := func() error {
		if err := s.ensureReachSchema(ctx, tx); err != nil {
			if !diMomentumBusyErr(err) {
				s.reachOff(role, fs, err.Error())
			}
			return err
		}
		if s.fault != nil {
			if err := s.fault("reach_insert"); err != nil {
				return err
			}
		}
		payload, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO di_momentum_reach_snapshots
(event_id, activation_id, scope, source, strategy_id, position_id, profile, definition_digest, snapshot_version, artifact_sha256,
 artifact_expires_at_ms, measurement_version, measurement_sha256, bar_open_ms, boundary_ms, anchor_close, atr, direction,
 payload_json, payload_sha256, run_id, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			snap.EventID, b.ActivationID, b.Scope, b.Source, b.StrategyID, b.PositionID, b.Profile, b.Digest, snap.SnapshotVersion, snap.ArtifactSHA256,
			snap.ArtifactExpiresAtMs, snap.MeasurementVersion, snap.MeasurementSHA256, snap.BarOpenMs, snap.BarCloseMs, snap.AnchorClose, snap.ATR, snap.Direction,
			string(payload), diMomentumSHA256Hex(payload), s.runID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE di_momentum_events SET message = ? WHERE event_id = ?`, enriched, ev.ID)
		return err
	}()
	if err != nil {
		if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT di_momentum_reach`); rerr != nil {
			return nil, fmt.Errorf("%v; the savepoint did not roll back: %w", err, rerr)
		}
		if _, rerr := tx.ExecContext(ctx, `RELEASE SAVEPOINT di_momentum_reach`); rerr != nil {
			return nil, fmt.Errorf("%v; the savepoint was not released: %w", err, rerr)
		}
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT di_momentum_reach`); err != nil {
		return nil, err
	}
	ev.BaseMessage = ev.Message
	ev.Message = enriched
	ev.Reach = snap
	return snap, nil
}

func (s *diMomentumStore) restoreReachSnapshot(ctx context.Context, tx *sql.Tx, b diMomentumReachBinding) (*diMomentumReachSnapshot, string) {
	var eventID, kind string
	err := tx.QueryRowContext(ctx, `SELECT event_id, kind FROM di_momentum_events WHERE activation_id = ? ORDER BY bar_open_ms DESC, created_at DESC LIMIT 1`,
		b.ActivationID).Scan(&eventID, &kind)
	if err != nil {
		return nil, "no event for the activation"
	}
	if kind != diMomentumEventAdverse {
		return nil, "the latest transition is not adverse"
	}
	var row diMomentumReachBinding
	var version int
	var artifactSHA, payload, payloadSHA string
	err = tx.QueryRowContext(ctx, `SELECT activation_id, scope, source, strategy_id, position_id, profile, definition_digest, snapshot_version,
artifact_sha256, payload_json, payload_sha256 FROM di_momentum_reach_snapshots WHERE event_id = ?`, eventID).Scan(
		&row.ActivationID, &row.Scope, &row.Source, &row.StrategyID, &row.PositionID, &row.Profile, &row.Digest, &version, &artifactSHA, &payload, &payloadSHA)
	if err != nil {
		return nil, "the latest adverse event has no reach snapshot"
	}
	if row != b {
		return nil, "the snapshot belongs to another partition, strategy, position, profile or activation"
	}
	if version != diMomentumReachSnapshotVersion || diMomentumSHA256Hex([]byte(payload)) != payloadSHA {
		return nil, "the snapshot payload does not verify"
	}
	var snap diMomentumReachSnapshot
	if err := diMomentumStrictDecode([]byte(payload), &snap); err != nil || snap.EventID != eventID || snap.ArtifactSHA256 != artifactSHA {
		return nil, "the snapshot payload does not verify"
	}
	return &snap, ""
}

func countDIMomentumReachSnapshots(db *StateDB) (int64, bool, error) {
	ok, err := tableExists(db, "di_momentum_reach_snapshots")
	if err != nil || !ok {
		return 0, false, err
	}
	var n int64
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM di_momentum_reach_snapshots`).Scan(&n); err != nil {
		return 0, true, err
	}
	return n, true, nil
}
