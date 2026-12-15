package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

type TransferExporterOpener func(ctx context.Context, path string) (storage.TransferExporter, error)
type TransferImporterOpener func(ctx context.Context, path string) (storage.TransferImporter, error)
type TransferApplierOpener func(ctx context.Context, path string) (storage.TransferApplier, error)
type TransferFileWriter func(ctx context.Context, path string, snapshot storage.TransferSnapshot) (storage.TransferManifest, error)
type TransferFileReader func(ctx context.Context, path string) (storage.TransferSnapshot, error)

// TransferManager coordinates read-only export/import planning, atomic
// portable SQLite snapshot publication, and atomic import apply.
type TransferManager struct {
	Projects     ProjectManager
	Open         TransferExporterOpener
	OpenImporter TransferImporterOpener
	OpenApplier  TransferApplierOpener
	WriteFile    TransferFileWriter
	ReadFile     TransferFileReader
	NewUUID      func() string
	Now          func() time.Time
}

// ExportResult is the public application summary returned by both dry-run and
// completed exports.
type ExportResult struct {
	DryRun             bool                              `json:"dry_run"`
	Path               string                            `json:"path"`
	ExportUUID         string                            `json:"export_uuid,omitempty"`
	FormatVersion      int                               `json:"format_version"`
	ExportedAt         *time.Time                        `json:"exported_at,omitempty"`
	SourceProject      string                            `json:"source_project"`
	Aliases            []string                          `json:"aliases"`
	SelectionMode      storage.TransferSelectionMode     `json:"selection_mode"`
	NextPelletNumber   *int64                            `json:"next_pellet_number,omitempty"`
	PelletCount        int                               `json:"pellet_count"`
	GroupCount         int                               `json:"group_count"`
	TargetCount        int                               `json:"target_count"`
	MissingTargetCount int                               `json:"missing_target_count"`
	CountsByStatus     storage.ExportStatusCounts        `json:"counts_by_status"`
	CountsByKind       storage.ExportKindCounts          `json:"counts_by_kind"`
	Groups             []storage.ExportGroupSummary      `json:"groups"`
	AddedTargets       []string                          `json:"added_targets"`
	OmittedTargets     []storage.ExportOmittedTarget     `json:"omitted_targets"`
	UnresolvedMentions []storage.ExportUnresolvedMention `json:"unresolved_mentions"`
	PrivateContext     []storage.ExportPrivateContext    `json:"private_context"`
	Warnings           []string                          `json:"warnings"`
}

// Export plans and optionally writes a standalone portable SQLite snapshot for
// one source project. It never mutates the live Pellets database or bootstraps
// a new project/workspace.
func (manager TransferManager) Export(
	ctx context.Context,
	database Database,
	workingDirectory string,
	selectedCode string,
	destinationPath string,
	selection storage.ExportSelection,
	dryRun bool,
) (ExportResult, error) {
	if manager.Open == nil || (!dryRun && manager.WriteFile == nil) {
		return ExportResult{}, domain.NewError(domain.Unexpected, "internal_error", "transfer manager is not configured", nil)
	}
	if destinationPath == "" {
		return ExportResult{}, domain.NewError(domain.Usage, "missing_export_path", "export requires a destination file path", nil)
	}

	resolvedPath := destinationPath
	if !filepath.IsAbs(resolvedPath) {
		resolvedPath = filepath.Join(workingDirectory, resolvedPath)
	}
	resolvedPath = filepath.Clean(resolvedPath)

	selector, err := manager.projectSelector(ctx, database, workingDirectory, selectedCode)
	if err != nil {
		return ExportResult{}, err
	}

	exporter, err := manager.Open(ctx, database.Path)
	if err != nil {
		return ExportResult{}, err
	}
	plan, planErr := exporter.PlanExport(ctx, selector, selection)
	if err := closeTransferExporter(exporter, planErr); err != nil {
		return ExportResult{}, err
	}

	if !dryRun && len(plan.OmittedTargets) > 0 {
		return ExportResult{}, omittedReviewTargetsError(plan.Snapshot.Manifest.SourceCode, plan.OmittedTargets)
	}

	result := ExportResult{
		DryRun:             dryRun,
		Path:               resolvedPath,
		FormatVersion:      plan.Snapshot.Manifest.FormatVersion,
		SourceProject:      plan.Snapshot.Manifest.SourceCode,
		Aliases:            plan.Snapshot.Aliases,
		SelectionMode:      plan.Snapshot.Manifest.SelectionMode,
		NextPelletNumber:   plan.Snapshot.Manifest.NextPelletNumber,
		PelletCount:        len(plan.Snapshot.Pellets),
		GroupCount:         len(plan.Snapshot.Groups),
		TargetCount:        len(plan.Snapshot.Targets),
		MissingTargetCount: plan.MissingTargetCount,
		CountsByStatus:     plan.CountsByStatus,
		CountsByKind:       plan.CountsByKind,
		Groups:             plan.Groups,
		AddedTargets:       plan.AddedTargets,
		OmittedTargets:     plan.OmittedTargets,
		UnresolvedMentions: plan.UnresolvedMentions,
		PrivateContext:     plan.PrivateContext,
		Warnings:           plan.Warnings,
	}

	if dryRun {
		return result, nil
	}

	snapshot := plan.Snapshot
	if manager.NewUUID != nil {
		snapshot.Manifest.ExportUUID = manager.NewUUID()
	} else {
		generated, uuidErr := storage.NewTransferUUID()
		if uuidErr != nil {
			return ExportResult{}, domain.WrapError(domain.Unexpected, "internal_error", "could not generate export UUID", nil, uuidErr)
		}
		snapshot.Manifest.ExportUUID = generated
	}
	if manager.Now != nil {
		snapshot.Manifest.ExportedAt = manager.Now().UTC().Truncate(time.Millisecond)
	} else {
		snapshot.Manifest.ExportedAt = time.Now().UTC().Truncate(time.Millisecond)
	}

	manifest, err := manager.WriteFile(ctx, resolvedPath, snapshot)
	if err != nil {
		return ExportResult{}, err
	}
	exportedAt := manifest.ExportedAt
	result.ExportUUID = manifest.ExportUUID
	result.ExportedAt = &exportedAt
	return result, nil
}

func (manager TransferManager) projectSelector(
	ctx context.Context,
	database Database,
	workingDirectory string,
	selectedCode string,
) (storage.ExportProjectSelector, error) {
	if selectedCode != "" {
		if err := domain.ValidateProjectCode(selectedCode); err != nil {
			return storage.ExportProjectSelector{}, err
		}
		return storage.ExportProjectSelector{Code: selectedCode}, nil
	}
	if manager.Projects.Discover.FindGitIdentity == nil || manager.Projects.Discover.NormalizePath == nil {
		return storage.ExportProjectSelector{}, projectManagerConfigurationError()
	}
	identity, err := manager.Projects.Discover.FindGitIdentity(ctx, workingDirectory)
	if err != nil {
		return storage.ExportProjectSelector{}, err
	}
	commonDir, err := manager.Projects.Discover.NormalizePath(database.Root, identity.GitCommonDir)
	if err != nil {
		return storage.ExportProjectSelector{}, err
	}
	return storage.ExportProjectSelector{GitCommonDir: &commonDir}, nil
}

func omittedReviewTargetsError(sourceProject string, omitted []storage.ExportOmittedTarget) error {
	targetIDs := make([]string, len(omitted))
	checkpointSet := make(map[string]bool)
	var checkpoints []string
	for i, item := range omitted {
		targetIDs[i] = item.Target
		for _, cp := range item.Checkpoints {
			if !checkpointSet[cp] {
				checkpointSet[cp] = true
				checkpoints = append(checkpoints, cp)
			}
		}
	}
	return domain.NewError(
		domain.Conflict,
		"omitted_review_targets",
		fmt.Sprintf(
			"selected review checkpoints require omitted surviving targets (%s); re-run with --include-targets to include them and their groups' context",
			strings.Join(targetIDs, ", "),
		),
		map[string]any{
			"source_project":  sourceProject,
			"omitted_targets": omitted,
			"target_ids":      targetIDs,
			"checkpoints":     checkpoints,
			"hint":            "re-run with --include-targets",
		},
	)
}

func closeTransferExporter(exporter storage.TransferExporter, operationErr error) error {
	closeErr := exporter.Close()
	if operationErr != nil {
		if closeErr != nil {
			return errors.Join(operationErr, closeErr)
		}
		return operationErr
	}
	if closeErr != nil {
		return domain.WrapError(domain.Storage, "database_close_failed", "could not close the Pellets database", nil, closeErr)
	}
	return nil
}

// ImportPreviewResult is the public application result returned by read-only
// `pl import FILE` planning.
type ImportPreviewResult struct {
	Path string
	Plan storage.ImportPlan
}

// PreviewImport validates a portable SQLite transfer file and plans an import
// against an initialized destination project without mutating the destination
// database or bootstrapping a project/workspace.
func (manager TransferManager) PreviewImport(
	ctx context.Context,
	database Database,
	workingDirectory string,
	selectedCode string,
	sourcePath string,
	options storage.ImportOptions,
) (ImportPreviewResult, error) {
	if manager.OpenImporter == nil || manager.ReadFile == nil {
		return ImportPreviewResult{}, domain.NewError(domain.Unexpected, "internal_error", "transfer manager is not configured for import", nil)
	}
	if sourcePath == "" {
		return ImportPreviewResult{}, domain.NewError(domain.Usage, "missing_import_path", "import requires a source FILE path", nil)
	}

	resolvedPath := sourcePath
	if !filepath.IsAbs(resolvedPath) {
		resolvedPath = filepath.Join(workingDirectory, resolvedPath)
	}
	resolvedPath = filepath.Clean(resolvedPath)

	selector, err := manager.projectSelector(ctx, database, workingDirectory, selectedCode)
	if err != nil {
		return ImportPreviewResult{}, err
	}

	snapshot, err := manager.ReadFile(ctx, resolvedPath)
	if err != nil {
		return ImportPreviewResult{}, err
	}

	importer, err := manager.OpenImporter(ctx, database.Path)
	if err != nil {
		return ImportPreviewResult{}, err
	}
	plan, planErr := importer.PlanImport(ctx, selector, snapshot, options)
	if err := closeTransferImporter(importer, planErr); err != nil {
		return ImportPreviewResult{}, err
	}

	return ImportPreviewResult{
		Path: resolvedPath,
		Plan: plan,
	}, nil
}

func closeTransferImporter(importer storage.TransferImporter, operationErr error) error {
	closeErr := importer.Close()
	if operationErr != nil {
		if closeErr != nil {
			return errors.Join(operationErr, closeErr)
		}
		return operationErr
	}
	if closeErr != nil {
		return domain.WrapError(domain.Storage, "database_close_failed", "could not close the Pellets database", nil, closeErr)
	}
	return nil
}

// ImportApplyResult is the public application result returned by atomic
// `pl import FILE --apply TOKEN` execution or its idempotent replay.
type ImportApplyResult struct {
	Path    string
	Receipt storage.ImportReceipt
}

// ApplyImport reads one stable validated snapshot of sourcePath, revalidates
// the plan under a SQLite write transaction, and atomically commits the import
// or replays an already-committed receipt for planToken.
func (manager TransferManager) ApplyImport(
	ctx context.Context,
	database Database,
	workingDirectory string,
	selectedCode string,
	sourcePath string,
	options storage.ImportOptions,
	planToken string,
) (ImportApplyResult, error) {
	if manager.OpenApplier == nil || manager.ReadFile == nil {
		return ImportApplyResult{}, domain.NewError(domain.Unexpected, "internal_error", "transfer manager is not configured for import apply", nil)
	}
	if sourcePath == "" {
		return ImportApplyResult{}, domain.NewError(domain.Usage, "missing_import_path", "import requires a source FILE path", nil)
	}
	planToken = strings.TrimSpace(planToken)
	if planToken == "" {
		return ImportApplyResult{}, domain.NewError(domain.Usage, "missing_apply_token", "--apply requires a non-empty plan token from pl import FILE", nil)
	}

	resolvedPath := sourcePath
	if !filepath.IsAbs(resolvedPath) {
		resolvedPath = filepath.Join(workingDirectory, resolvedPath)
	}
	resolvedPath = filepath.Clean(resolvedPath)

	selector, err := manager.projectSelector(ctx, database, workingDirectory, selectedCode)
	if err != nil {
		return ImportApplyResult{}, err
	}

	snapshot, err := manager.ReadFile(ctx, resolvedPath)
	if err != nil {
		return ImportApplyResult{}, err
	}

	applier, err := manager.OpenApplier(ctx, database.Path)
	if err != nil {
		return ImportApplyResult{}, err
	}
	receipt, applyErr := applier.ApplyImport(ctx, selector, snapshot, options, planToken)
	if err := closeTransferApplier(applier, applyErr); err != nil {
		return ImportApplyResult{}, err
	}

	return ImportApplyResult{
		Path:    resolvedPath,
		Receipt: receipt,
	}, nil
}

func closeTransferApplier(applier storage.TransferApplier, operationErr error) error {
	closeErr := applier.Close()
	if operationErr != nil {
		if closeErr != nil {
			return errors.Join(operationErr, closeErr)
		}
		return operationErr
	}
	if closeErr != nil {
		return domain.WrapError(domain.Storage, "database_close_failed", "could not close the Pellets database", nil, closeErr)
	}
	return nil
}
