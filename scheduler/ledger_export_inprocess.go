package main

import (
	"context"
	"fmt"
	"os"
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

type ledgerInProcessSelection struct {
	Strategy         StrategyConfig
	Ident            storageIdentity
	ProjectionRaw    []byte
	ProjectionDigest string
}

type ledgerInProcessBuildRequest struct {
	Store     *StateStore
	Journal   *settingsJournal
	Selection ledgerInProcessSelection
	Candidate settingsJournalCandidate
	Partition RiskPartition
	Limits    ledgerViewLimits
	Clock     func() time.Time
}

type ledgerInProcessBuild struct {
	Data    []byte
	SHA256  string
	Events  int
	recheck func() error
}

func (b ledgerInProcessBuild) publish(target ledgerOutputTarget) error {
	return publishLedgerFile(target, b.Data, b.recheck)
}

func selectLedgerInProcess(cfg *Config, ident storageIdentityMap, part RiskPartition, id string) (ledgerInProcessSelection, error) {
	if cfg == nil {
		return ledgerInProcessSelection{}, fmt.Errorf("an in-process ledger export needs the running configuration")
	}
	strategies := append([]StrategyConfig(nil), cfg.Strategies...)
	sc, si, err := selectLedgerStrategy(strategies, ident, part, id, "running configuration")
	if err != nil {
		return ledgerInProcessSelection{}, err
	}
	raw, digest, err := settingsProjectionCanonical(buildSettingsProjection(cfg, sc))
	if err != nil {
		return ledgerInProcessSelection{}, err
	}
	return ledgerInProcessSelection{
		Strategy:         sc,
		Ident:            si,
		ProjectionRaw:    raw,
		ProjectionDigest: digest,
	}, nil
}

func buildLedgerInProcess(ctx context.Context, req ledgerInProcessBuildRequest) (ledgerInProcessBuild, error) {
	if req.Store == nil {
		return ledgerInProcessBuild{}, fmt.Errorf("an in-process ledger export needs the running state store")
	}
	limits := req.Limits.withDefaults()
	sc := req.Selection.Strategy
	si := req.Selection.Ident
	cand := req.Candidate
	view, err := req.Store.ReadLedgerView(ctx, ledgerViewRequest{
		ProcessID: sc.ID, Partition: req.Partition, PageSize: ledgerExportPageSize, Limits: limits,
		Kind: ledgerSourceInProcess, Candidate: &cand, Clock: req.Clock,
	})
	if err != nil {
		return ledgerInProcessBuild{}, err
	}
	if view.Ident != si {
		return ledgerInProcessBuild{}, fmt.Errorf("%w: strategy %q resolved to %s/%q at read time, %s/%q at selection", errLedgerViewOwnership, sc.ID, view.Ident.Role, view.Ident.StorageID, si.Role, si.StorageID)
	}
	recheck := func() error {
		if got := req.Journal.exportToken(sc.ID); got != cand.Token {
			return fmt.Errorf("%w: journal token changed from %+v to %+v", errLedgerViewRace, cand.Token, got)
		}
		return nil
	}
	if err := recheck(); err != nil {
		return ledgerInProcessBuild{}, err
	}
	display := ledgerProjectionConfig{
		Basis:            ledgerConfigBasisInProcess,
		Projection:       req.Selection.ProjectionRaw,
		ProjectionDigest: req.Selection.ProjectionDigest,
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
		return ledgerInProcessBuild{}, err
	}
	data, sum, err := encodeLedgerExport(doc)
	if err != nil {
		return ledgerInProcessBuild{}, err
	}
	if len(data) > limits.MaxArtifactBytes {
		return ledgerInProcessBuild{}, fmt.Errorf("%w: %d bytes exceed %d", errLedgerViewArtifactSize, len(data), limits.MaxArtifactBytes)
	}
	if err := ctx.Err(); err != nil {
		return ledgerInProcessBuild{}, fmt.Errorf("ledger read cancelled: %w", err)
	}
	return ledgerInProcessBuild{
		Data:    data,
		SHA256:  sum,
		Events:  len(doc.Events),
		recheck: recheck,
	}, nil
}

func publishLedgerInRunDir(root *os.Root, dir, name string, b ledgerInProcessBuild) error {
	if root != nil {
		return publishLedgerFileToRoot(root, name, filepath.Join(dir, name), b.Data, b.recheck)
	}
	target, err := resolveLedgerOutputTarget(filepath.Join(dir, name), nil, "output")
	if err != nil {
		return err
	}
	return b.publish(target)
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
	sel, err := selectLedgerInProcess(req.Config, req.Store.ident, req.Partition, req.StrategyID)
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	target, err := resolveLedgerOutputTarget(req.OutputPath, req.protectedDirs(), "output")
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	req.Journal.writePending(ctx, sel.Strategy.ID)
	cand := req.Journal.exportCandidate(sel.Strategy.ID)
	built, err := buildLedgerInProcess(ctx, ledgerInProcessBuildRequest{
		Store:     req.Store,
		Journal:   req.Journal,
		Selection: sel,
		Candidate: cand,
		Partition: req.Partition,
		Limits:    req.Limits,
		Clock:     req.Clock,
	})
	if err != nil {
		return ledgerInProcessResult{}, err
	}
	if err := built.publish(target); err != nil {
		return ledgerInProcessResult{}, err
	}
	return ledgerInProcessResult{Path: target.Final, ArtifactSHA256: built.SHA256, Events: built.Events}, nil
}

var nullJSON = []byte("null")
