package main

import (
	"context"
	"fmt"
	"path/filepath"
	"time"
)

type ledgerInProcessRequest struct {
	Store      *StateStore
	Journal    *settingsJournal
	Config     *Config
	ConfigPath string
	Partition  RiskPartition
	StrategyID string
	OutputPath string
	Limits     ledgerViewLimits
	Clock      func() time.Time
}

type ledgerInProcessResult struct {
	Path           string
	ArtifactSHA256 string
	Events         int
}

func (req ledgerInProcessRequest) protectedDirs() []string {
	var dirs []string
	if req.ConfigPath != "" {
		dirs = append(dirs, filepath.Dir(req.ConfigPath))
	}
	if req.Store != nil {
		for _, f := range req.Store.layout.Files {
			if f.Path != "" && !isInMemoryDBPath(f.Path) {
				dirs = append(dirs, filepath.Dir(f.Path))
			}
			if f.Canonical != "" {
				dirs = append(dirs, filepath.Dir(f.Canonical))
			}
		}
	}
	return dirs
}

func exportLedgerInProcess(ctx context.Context, req ledgerInProcessRequest) (ledgerInProcessResult, error) {
	if req.Store == nil || req.Config == nil {
		return ledgerInProcessResult{}, fmt.Errorf("an in-process ledger export needs the running state store and configuration")
	}
	limits := req.Limits.withDefaults()
	strategies := append([]StrategyConfig(nil), req.Config.Strategies...)
	sc, si, err := selectLedgerStrategy(strategies, req.Store.ident, req.Partition, req.StrategyID, "running configuration")
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	target, err := resolveLedgerOutputTarget(req.OutputPath, req.protectedDirs(), "output")
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	cand := req.Journal.exportCandidate(sc.ID)
	view, err := req.Store.ReadLedgerView(ctx, ledgerViewRequest{
		ProcessID: sc.ID, Partition: req.Partition, PageSize: ledgerExportPageSize, Limits: limits,
		Kind: ledgerSourceInProcess, Candidate: &cand, Clock: req.Clock,
	})
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	if view.Ident != si {
		return ledgerInProcessResult{}, fmt.Errorf("%w: strategy %q resolved to %s/%q at read time, %s/%q at selection", errLedgerViewOwnership, sc.ID, view.Ident.Role, view.Ident.StorageID, si.Role, si.StorageID)
	}
	recheck := func() error {
		if got := req.Journal.exportToken(sc.ID); got != cand.Token {
			return fmt.Errorf("%w: journal token changed from %+v to %+v", errLedgerViewRace, cand.Token, got)
		}
		return nil
	}
	if err := recheck(); err != nil {
		return ledgerInProcessResult{}, err
	}
	raw, digest, err := settingsProjectionCanonical(buildSettingsProjection(req.Config, sc))
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	display := ledgerProjectionConfig{
		Basis:            ledgerConfigBasisInProcess,
		Projection:       raw,
		ProjectionDigest: digest,
		Strategy:         nullJSON,
		Regime:           nullJSON,
		PortfolioRisk:    nullJSON,
		Note:             ledgerInProcessConfigNote,
	}
	source := ledgerInProcessSource{
		Partition:       req.Partition.String(),
		SourceRole:      string(view.Ident.Role),
		ReadStartedAt:   formatLedgerTimestamp(view.ReadStartedAt),
		ReadCompletedAt: formatLedgerTimestamp(view.ReadCompletedAt),
		Consistency:     ledgerInProcessConsistency,
		Diagnostics:     ledgerInProcessDiagnostics{SQLiteDataVersion: view.DataVersion, Note: ledgerInProcessDataVersionNote},
	}
	if view.Journal != nil {
		source.OwnerBinding = view.Journal.OwnerBinding
		source.SealBinding = view.Journal.SealBinding
	}
	doc, err := buildLedgerExportDocument(ledgerSourceInProcess, source, view, sc, req.Partition, display)
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	data, sum, err := encodeLedgerExport(doc)
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	if len(data) > limits.MaxArtifactBytes {
		return ledgerInProcessResult{}, fmt.Errorf("%w: %d bytes exceed %d", errLedgerViewArtifactSize, len(data), limits.MaxArtifactBytes)
	}
	if err := ctx.Err(); err != nil {
		return ledgerInProcessResult{}, fmt.Errorf("ledger read cancelled: %w", err)
	}
	if err := publishLedgerFile(target, data, recheck); err != nil {
		return ledgerInProcessResult{}, err
	}
	return ledgerInProcessResult{Path: target.Final, ArtifactSHA256: sum, Events: len(doc.Events)}, nil
}

var nullJSON = []byte("null")
