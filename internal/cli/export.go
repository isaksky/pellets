package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"pellets/internal/app"
	"pellets/internal/domain"
	"pellets/internal/output"
	"pellets/internal/storage"
)

// ExportCommand exports one source project or explicit subset of groups and
// pellets to a standalone versioned SQLite transfer file.
func ExportCommand(manager app.TransferManager) Command {
	return Command{
		Name:    "export",
		Summary: "Export projects, groups, and pellets to a portable SQLite file.",
		Usage:   "pl export FILE (--all | --group NAME ... | --pellet ID ...) [--include-targets] [--dry-run]",
		Parse:   parseExport,
		Run: func(ctx context.Context, invocation Invocation) (any, error) {
			input := invocation.Input.(exportInput)
			result, err := manager.Export(
				ctx,
				invocationDatabase(invocation),
				invocation.WorkingDirectory,
				invocation.Globals.Project,
				input.Path,
				storage.ExportSelection{
					All:            input.All,
					Groups:         input.Groups,
					Pellets:        input.Pellets,
					IncludeTargets: input.IncludeTargets,
				},
				input.DryRun,
			)
			if err != nil {
				return nil, err
			}
			return newExportData(result), nil
		},
	}
}

type exportInput struct {
	Path           string
	All            bool
	Groups         []string
	Pellets        []domain.PelletReference
	IncludeTargets bool
	DryRun         bool
}

func parseExport(args []string) (any, error) {
	var input exportInput
	pathSet := false
	seen := make(map[string]bool)

	for len(args) > 0 {
		argument := args[0]
		if !strings.HasPrefix(argument, "-") {
			if pathSet {
				return nil, unexpectedArgument(argument)
			}
			if argument == "" {
				return nil, missingExportPath()
			}
			input.Path = argument
			pathSet = true
			args = args[1:]
			continue
		}

		name, value, hasValue := splitOption(argument)
		switch name {
		case "--all", "--include-targets", "--dry-run":
			if seen[name] {
				return nil, duplicateCommandFlag(name)
			}
			seen[name] = true
			if hasValue {
				return nil, flagTakesNoValue(name)
			}
			switch name {
			case "--all":
				input.All = true
			case "--include-targets":
				input.IncludeTargets = true
			case "--dry-run":
				input.DryRun = true
			}
			args = args[1:]
		case "--group":
			var err error
			value, args, err = takeCommandFlagValue(args, name, value, hasValue, false, false)
			if err != nil {
				return nil, err
			}
			if err := storage.ValidateGroupName(value); err != nil {
				return nil, err
			}
			input.Groups = append(input.Groups, value)
		case "--pellet":
			var err error
			value, args, err = takeCommandFlagValue(args, name, value, hasValue, false, false)
			if err != nil {
				return nil, err
			}
			reference, err := domain.ParsePelletReference(value)
			if err != nil {
				return nil, err
			}
			input.Pellets = append(input.Pellets, reference)
		default:
			return nil, unknownFlag(name)
		}
	}

	if !pathSet {
		return nil, missingExportPath()
	}
	if !input.All && len(input.Groups) == 0 && len(input.Pellets) == 0 {
		return nil, domain.NewError(
			domain.Usage,
			"missing_selection",
			"export requires --all or at least one --group or --pellet selector",
			nil,
		)
	}
	if input.All && len(input.Groups) > 0 {
		return nil, conflictingFlags("--all", "--group")
	}
	if input.All && len(input.Pellets) > 0 {
		return nil, conflictingFlags("--all", "--pellet")
	}
	return input, nil
}

func missingExportPath() error {
	return domain.NewError(domain.Usage, "missing_export_path", "export requires a destination FILE path", nil)
}

type exportData struct {
	DryRun             bool                              `json:"dry_run"`
	Path               string                            `json:"path"`
	ExportUUID         string                            `json:"export_uuid,omitempty"`
	FormatVersion      int                               `json:"format_version"`
	ExportedAt         *string                           `json:"exported_at,omitempty"`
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

func newExportData(result app.ExportResult) exportData {
	data := exportData{
		DryRun:             result.DryRun,
		Path:               result.Path,
		ExportUUID:         result.ExportUUID,
		FormatVersion:      result.FormatVersion,
		SourceProject:      result.SourceProject,
		Aliases:            nonNilSlice(result.Aliases),
		SelectionMode:      result.SelectionMode,
		NextPelletNumber:   result.NextPelletNumber,
		PelletCount:        result.PelletCount,
		GroupCount:         result.GroupCount,
		TargetCount:        result.TargetCount,
		MissingTargetCount: result.MissingTargetCount,
		CountsByStatus:     result.CountsByStatus,
		CountsByKind:       result.CountsByKind,
		Groups:             nonNilSlice(result.Groups),
		AddedTargets:       nonNilSlice(result.AddedTargets),
		OmittedTargets:     nonNilSlice(result.OmittedTargets),
		UnresolvedMentions: nonNilSlice(result.UnresolvedMentions),
		PrivateContext:     nonNilSlice(result.PrivateContext),
		Warnings:           nonNilSlice(result.Warnings),
	}
	if result.ExportedAt != nil {
		formatted := output.FormatTimestamp(*result.ExportedAt)
		data.ExportedAt = &formatted
	}
	return data
}

func nonNilSlice[T any](items []T) []T {
	if items == nil {
		return make([]T, 0)
	}
	return items
}

func (data exportData) RenderHuman(w io.Writer) error {
	if data.DryRun {
		if len(data.OmittedTargets) > 0 {
			if _, err := fmt.Fprintf(w, "Dry run: selection from %s has %d omitted review target(s) (%d pellets, %d groups)\n",
				data.SourceProject, len(data.OmittedTargets), data.PelletCount, data.GroupCount); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(w, "Dry run: would export %d pellets and %d groups from %s to %s\n",
				data.PelletCount, data.GroupCount, data.SourceProject, data.Path); err != nil {
				return err
			}
		}
	} else {
		if _, err := fmt.Fprintf(w, "Exported %d pellets and %d groups from %s to %s\n",
			data.PelletCount, data.GroupCount, data.SourceProject, data.Path); err != nil {
			return err
		}
	}

	if data.SelectionMode == storage.TransferSelectionAll && data.NextPelletNumber != nil {
		if _, err := fmt.Fprintf(w, "selection: %s (next number: %d)\n", data.SelectionMode, *data.NextPelletNumber); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "selection: %s\n", data.SelectionMode); err != nil {
			return err
		}
	}
	if data.ExportUUID != "" {
		if _, err := fmt.Fprintf(w, "format: transfer v%d  uuid: %s\n", data.FormatVersion, data.ExportUUID); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintf(w, "format: transfer v%d\n", data.FormatVersion); err != nil {
			return err
		}
	}
	if len(data.Aliases) > 0 {
		if _, err := fmt.Fprintf(w, "aliases: %s\n", strings.Join(data.Aliases, ", ")); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "status: open=%d in_progress=%d closed=%d maybe_later=%d\n",
		data.CountsByStatus.Open, data.CountsByStatus.InProgress, data.CountsByStatus.Closed, data.CountsByStatus.MaybeLater); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "kind: ordinary=%d review_checkpoint=%d\n",
		data.CountsByKind.Ordinary, data.CountsByKind.ReviewCheckpoint); err != nil {
		return err
	}
	if data.TargetCount > 0 {
		if _, err := fmt.Fprintf(w, "review targets: %d (missing=%d)\n", data.TargetCount, data.MissingTargetCount); err != nil {
			return err
		}
	}

	if len(data.Groups) > 0 {
		if _, err := fmt.Fprintln(w, "Groups:"); err != nil {
			return err
		}
		for _, g := range data.Groups {
			line := fmt.Sprintf("  %s  members=%d  context=%d bytes", g.Name, g.MemberCount, g.ContextBytes)
			if !g.Explicit && len(g.CarriedBy) > 0 {
				line += fmt.Sprintf("  [carried by %s]", strings.Join(g.CarriedBy, ", "))
			}
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}

	if len(data.AddedTargets) > 0 {
		if _, err := fmt.Fprintf(w, "Added targets: %s\n", strings.Join(data.AddedTargets, ", ")); err != nil {
			return err
		}
	}

	if len(data.OmittedTargets) > 0 {
		if _, err := fmt.Fprintln(w, "Omitted targets:"); err != nil {
			return err
		}
		for _, omitted := range data.OmittedTargets {
			if _, err := fmt.Fprintf(w, "  %s  (required by %s)\n", omitted.Target, strings.Join(omitted.Checkpoints, ", ")); err != nil {
				return err
			}
		}
	}

	if len(data.UnresolvedMentions) > 0 {
		if _, err := fmt.Fprintln(w, "Unresolved mentions:"); err != nil {
			return err
		}
		for _, mention := range data.UnresolvedMentions {
			if _, err := fmt.Fprintf(w, "  %s  (in %s)\n", mention.Reference, strings.Join(mention.Sources, ", ")); err != nil {
				return err
			}
		}
	}

	if len(data.Warnings) > 0 {
		if _, err := fmt.Fprintln(w, "Warnings:"); err != nil {
			return err
		}
		for _, warning := range data.Warnings {
			if _, err := fmt.Fprintf(w, "  %s\n", warning); err != nil {
				return err
			}
		}
	}
	return nil
}
