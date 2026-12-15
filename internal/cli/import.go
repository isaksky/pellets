package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"pellets/internal/app"
	"pellets/internal/domain"
	"pellets/internal/storage"
)

// ImportCommand validates a portable SQLite transfer file and either produces
// a read-only import preview (with deterministic ID maps, group resolutions,
// queue changes, text diffs, warnings, conflicts, and an apply token) or
// atomically applies a previewed plan when --apply TOKEN is supplied.
func ImportCommand(manager app.TransferManager) Command {
	return Command{
		Name:    "import",
		Summary: "Preview or atomically apply a portable SQLite transfer file.",
		Usage:   "pl import FILE [--apply TOKEN] [--preserve-numbers] [--rename-group SOURCE NEW ...] [--use-group SOURCE EXISTING ...] [--map-ref OLD EXISTING ...] [--literal MATCH_ID ...] [--literal-refs] [--keep-unmapped] [--copy-again]",
		Parse:   parseImport,
		Run: func(ctx context.Context, invocation Invocation) (any, error) {
			input := invocation.Input.(importInput)
			options := storage.ImportOptions{
				PreserveNumbers: input.PreserveNumbers,
				RenameGroups:    input.RenameGroups,
				UseGroups:       input.UseGroups,
				MapRefs:         input.MapRefs,
				LiteralMatchIDs: input.LiteralMatchIDs,
				LiteralRefs:     input.LiteralRefs,
				KeepUnmapped:    input.KeepUnmapped,
				CopyAgain:       input.CopyAgain,
			}
			if input.ApplyToken != "" {
				result, err := manager.ApplyImport(
					ctx,
					invocationDatabase(invocation),
					invocation.WorkingDirectory,
					invocation.Globals.Project,
					input.Path,
					options,
					input.ApplyToken,
				)
				if err != nil {
					return nil, err
				}
				return newImportApplyData(result), nil
			}
			result, err := manager.PreviewImport(
				ctx,
				invocationDatabase(invocation),
				invocation.WorkingDirectory,
				invocation.Globals.Project,
				input.Path,
				options,
			)
			if err != nil {
				return nil, err
			}
			return newImportPreviewData(result), nil
		},
	}
}

type importInput struct {
	Path            string
	ApplyToken      string
	PreserveNumbers bool
	RenameGroups    []storage.ImportGroupRule
	UseGroups       []storage.ImportGroupRule
	MapRefs         []storage.ImportRefRule
	LiteralMatchIDs []string
	LiteralRefs     bool
	KeepUnmapped    bool
	CopyAgain       bool
}

func parseImport(args []string) (any, error) {
	var input importInput
	pathSet := false
	seen := make(map[string]bool)

	for len(args) > 0 {
		argument := args[0]
		if !strings.HasPrefix(argument, "-") {
			if pathSet {
				return nil, unexpectedArgument(argument)
			}
			if argument == "" {
				return nil, missingImportPath()
			}
			input.Path = argument
			pathSet = true
			args = args[1:]
			continue
		}

		name, value, hasValue := splitOption(argument)
		switch name {
		case "--apply":
			if seen[name] {
				return nil, duplicateCommandFlag(name)
			}
			seen[name] = true
			var err error
			value, args, err = takeCommandFlagValue(args, name, value, hasValue, false, false)
			if err != nil {
				return nil, err
			}
			if strings.TrimSpace(value) == "" {
				return nil, domain.NewError(domain.Usage, "missing_apply_token", "--apply requires a non-empty plan token", map[string]any{"flag": name})
			}
			input.ApplyToken = strings.TrimSpace(value)
		case "--preserve-numbers", "--literal-refs", "--keep-unmapped", "--copy-again":
			if seen[name] {
				return nil, duplicateCommandFlag(name)
			}
			seen[name] = true
			if hasValue {
				return nil, flagTakesNoValue(name)
			}
			switch name {
			case "--preserve-numbers":
				input.PreserveNumbers = true
			case "--literal-refs":
				input.LiteralRefs = true
			case "--keep-unmapped":
				input.KeepUnmapped = true
			case "--copy-again":
				input.CopyAgain = true
			}
			args = args[1:]
		case "--rename-group":
			var source, target string
			var err error
			source, target, args, err = takeCommandFlagPair(args, name, hasValue, "SOURCE NEW")
			if err != nil {
				return nil, err
			}
			if err := storage.ValidateGroupName(source); err != nil {
				return nil, err
			}
			if err := storage.ValidateGroupName(target); err != nil {
				return nil, err
			}
			input.RenameGroups = append(input.RenameGroups, storage.ImportGroupRule{
				Source: source,
				Target: target,
			})
		case "--use-group":
			var source, existing string
			var err error
			source, existing, args, err = takeCommandFlagPair(args, name, hasValue, "SOURCE EXISTING")
			if err != nil {
				return nil, err
			}
			if err := storage.ValidateGroupName(source); err != nil {
				return nil, err
			}
			if err := storage.ValidateGroupName(existing); err != nil {
				return nil, err
			}
			input.UseGroups = append(input.UseGroups, storage.ImportGroupRule{
				Source: source,
				Target: existing,
			})
		case "--map-ref":
			var oldRaw, existingRaw string
			var err error
			oldRaw, existingRaw, args, err = takeCommandFlagPair(args, name, hasValue, "OLD EXISTING")
			if err != nil {
				return nil, err
			}
			oldRef, err := domain.ParsePelletReference(oldRaw)
			if err != nil {
				return nil, err
			}
			existingRef, err := domain.ParsePelletReference(existingRaw)
			if err != nil {
				return nil, err
			}
			input.MapRefs = append(input.MapRefs, storage.ImportRefRule{
				Old:      oldRef,
				Existing: existingRef,
			})
		case "--literal":
			var err error
			value, args, err = takeCommandFlagValue(args, name, value, hasValue, false, false)
			if err != nil {
				return nil, err
			}
			input.LiteralMatchIDs = append(input.LiteralMatchIDs, value)
		default:
			return nil, unknownFlag(name)
		}
	}

	if !pathSet {
		return nil, missingImportPath()
	}
	if input.LiteralRefs && len(input.LiteralMatchIDs) > 0 {
		return nil, conflictingFlags("--literal-refs", "--literal")
	}
	if input.LiteralRefs && len(input.MapRefs) > 0 {
		return nil, conflictingFlags("--literal-refs", "--map-ref")
	}
	return input, nil
}

func takeCommandFlagPair(args []string, name string, hasValue bool, signature string) (string, string, []string, error) {
	if hasValue {
		return "", "", nil, domain.NewError(
			domain.Usage,
			"missing_flag_value",
			fmt.Sprintf("flag %q requires two separate values (%s)", name, signature),
			map[string]any{"flag": name},
		)
	}
	if len(args) < 3 || args[1] == "" || args[2] == "" || strings.HasPrefix(args[1], "-") || strings.HasPrefix(args[2], "-") {
		return "", "", nil, domain.NewError(
			domain.Usage,
			"missing_flag_value",
			fmt.Sprintf("flag %q requires two values (%s)", name, signature),
			map[string]any{"flag": name},
		)
	}
	return args[1], args[2], args[3:], nil
}

func missingImportPath() error {
	return domain.NewError(domain.Usage, "missing_import_path", "import requires a source FILE path", nil)
}

type importPreviewData struct {
	Mode                   string                           `json:"mode"`
	Applicable             bool                             `json:"applicable"`
	PlanToken              string                           `json:"plan_token,omitempty"`
	Path                   string                           `json:"path"`
	FileDigest             string                           `json:"file_digest"`
	ExportUUID             string                           `json:"export_uuid"`
	FormatVersion          int                              `json:"format_version"`
	SourceProject          string                           `json:"source_project"`
	SourceAliases          []string                         `json:"source_aliases"`
	SelectionMode          storage.TransferSelectionMode    `json:"selection_mode"`
	DestinationProject     string                           `json:"destination_project"`
	DestinationProjectID   int64                            `json:"destination_project_id"`
	DestinationAliases     []string                         `json:"destination_aliases"`
	NextPelletNumberBefore int64                            `json:"next_pellet_number_before"`
	NextPelletNumberAfter  int64                            `json:"next_pellet_number_after"`
	Options                storage.ImportResolvedOptions    `json:"options"`
	Counts                 storage.ImportCounts             `json:"counts"`
	IDMap                  []storage.ImportPelletMapping    `json:"id_map"`
	Reservations           []storage.ImportReservation      `json:"reservations"`
	Groups                 []storage.ImportGroupResolution  `json:"groups"`
	Queue                  storage.ImportQueuePlan          `json:"queue"`
	LifecycleChanges       []storage.ImportLifecycleChange  `json:"lifecycle_changes"`
	ReviewCheckpoints      []storage.ImportCheckpointPlan   `json:"review_checkpoints"`
	TextDiffs              []storage.ImportTextDiff         `json:"text_diffs"`
	TextMatches            []storage.ImportTextMatch        `json:"text_matches"`
	OmittedReferences      []storage.ImportOmittedReference `json:"omitted_references"`
	Warnings               []string                         `json:"warnings"`
	Conflicts              []storage.ImportConflict         `json:"conflicts"`
}

func newImportPreviewData(result app.ImportPreviewResult) importPreviewData {
	p := result.Plan
	opts := p.Options
	opts.RenameGroups = nonNilSlice(opts.RenameGroups)
	opts.UseGroups = nonNilSlice(opts.UseGroups)
	opts.MapRefs = nonNilSlice(opts.MapRefs)
	opts.LiteralMatchIDs = nonNilSlice(opts.LiteralMatchIDs)

	queue := p.Queue
	queue.AppendedOrder = nonNilSlice(queue.AppendedOrder)

	checkpoints := nonNilSlice(p.ReviewCheckpoints)
	for i := range checkpoints {
		checkpoints[i].Targets = nonNilSlice(checkpoints[i].Targets)
	}

	omitted := nonNilSlice(p.OmittedReferences)
	for i := range omitted {
		omitted[i].Tokens = nonNilSlice(omitted[i].Tokens)
		omitted[i].MatchIDs = nonNilSlice(omitted[i].MatchIDs)
	}

	return importPreviewData{
		Mode:                   "preview",
		Applicable:             p.Applicable,
		PlanToken:              p.PlanToken,
		Path:                   result.Path,
		FileDigest:             p.FileDigest,
		ExportUUID:             p.ExportUUID,
		FormatVersion:          p.FormatVersion,
		SourceProject:          p.SourceProject,
		SourceAliases:          nonNilSlice(p.SourceAliases),
		SelectionMode:          p.SelectionMode,
		DestinationProject:     p.DestinationProject,
		DestinationProjectID:   p.DestinationProjectID,
		DestinationAliases:     nonNilSlice(p.DestinationAliases),
		NextPelletNumberBefore: p.NextPelletNumberBefore,
		NextPelletNumberAfter:  p.NextPelletNumberAfter,
		Options:                opts,
		Counts:                 p.Counts,
		IDMap:                  nonNilSlice(p.IDMap),
		Reservations:           nonNilSlice(p.Reservations),
		Groups:                 nonNilSlice(p.Groups),
		Queue:                  queue,
		LifecycleChanges:       nonNilSlice(p.LifecycleChanges),
		ReviewCheckpoints:      checkpoints,
		TextDiffs:              nonNilSlice(p.TextDiffs),
		TextMatches:            nonNilSlice(p.TextMatches),
		OmittedReferences:      omitted,
		Warnings:               nonNilSlice(p.Warnings),
		Conflicts:              nonNilSlice(p.Conflicts),
	}
}

func (data importPreviewData) RenderHuman(w io.Writer) error {
	statusLabel := "applicable"
	if !data.Applicable {
		statusLabel = fmt.Sprintf("blocked: %d conflict(s)", len(data.Conflicts))
	}
	if _, err := fmt.Fprintf(w, "Import preview: %d pellets and %d groups from %s into %s (%s)\n",
		data.Counts.Pellets, data.Counts.Groups, data.SourceProject, data.DestinationProject, statusLabel); err != nil {
		return err
	}
	numbering := "default"
	if data.Options.PreserveNumbers {
		numbering = "preserve-numbers"
	}
	if _, err := fmt.Fprintf(w, "file: %s  (transfer v%d, selection=%s, uuid=%s)\n",
		data.Path, data.FormatVersion, data.SelectionMode, data.ExportUUID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "numbering: %s  next_pellet_number: %d -> %d\n",
		numbering, data.NextPelletNumberBefore, data.NextPelletNumberAfter); err != nil {
		return err
	}
	if len(data.SourceAliases) > 0 {
		if _, err := fmt.Fprintf(w, "source aliases: %s\n", strings.Join(data.SourceAliases, ", ")); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(w, "destination status: open=%d closed=%d maybe_later=%d  (kind: ordinary=%d review_checkpoint=%d)\n",
		data.Counts.ByDestinationStatus.Open, data.Counts.ByDestinationStatus.Closed, data.Counts.ByDestinationStatus.MaybeLater,
		data.Counts.ByKind.Ordinary, data.Counts.ByKind.ReviewCheckpoint); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "queue: existing_active=%d appended_active=%d closed=%d maybe_later=%d removed_reviews=%d rebalance=%t\n",
		data.Queue.ExistingActiveCount, data.Queue.AppendedActiveCount, data.Queue.ClosedCount,
		data.Queue.MaybeLaterCount, data.Queue.RemovedReviewCount, data.Queue.RebalanceRequired); err != nil {
		return err
	}

	if len(data.IDMap) > 0 {
		if _, err := fmt.Fprintln(w, "ID map:"); err != nil {
			return err
		}
		for _, m := range data.IDMap {
			line := fmt.Sprintf("  %s -> %s  (%s, %s", m.SourceID, m.DestinationID, m.Kind, m.DestinationStatus)
			if m.SourceStatus != m.DestinationStatus {
				line += fmt.Sprintf(" from %s", m.SourceStatus)
			}
			if m.GroupName != nil {
				line += fmt.Sprintf(", group=%s", *m.GroupName)
			}
			if m.ReviewRemoved {
				line += ", removed"
			}
			line += ")"
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}

	if len(data.Reservations) > 0 {
		if _, err := fmt.Fprintln(w, "Missing target reservations:"); err != nil {
			return err
		}
		for _, r := range data.Reservations {
			if _, err := fmt.Fprintf(w, "  %s -> %s (reserved unused)\n", r.SourceID, r.DestinationID); err != nil {
				return err
			}
		}
	}

	if len(data.Groups) > 0 {
		if _, err := fmt.Fprintln(w, "Groups:"); err != nil {
			return err
		}
		for _, g := range data.Groups {
			line := fmt.Sprintf("  %s -> %s  [%s, members=%d", g.SourceName, g.DestinationName, g.Action, g.MemberCount)
			switch g.Action {
			case storage.ImportGroupUseExisting:
				if g.ExistingRevision != nil {
					line += fmt.Sprintf(", existing rev=%d", *g.ExistingRevision)
				}
				if g.DiscardedIncomingContext {
					line += fmt.Sprintf(", discarded=%d bytes", g.DiscardedContextBytes)
				}
			case storage.ImportGroupConflict:
				if g.ExistingRevision != nil {
					line += fmt.Sprintf(", existing rev=%d", *g.ExistingRevision)
				}
			default:
				line += fmt.Sprintf(", context=%d bytes", g.RewrittenContextBytes)
			}
			line += "]"
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
			if g.ContextDiff != "" {
				if err := writeIndentedBlock(w, "    ", g.ContextDiff); err != nil {
					return err
				}
			}
		}
	}

	if len(data.LifecycleChanges) > 0 {
		if _, err := fmt.Fprintln(w, "Lifecycle changes:"); err != nil {
			return err
		}
		for _, lc := range data.LifecycleChanges {
			if _, err := fmt.Fprintf(w, "  %s -> %s: %s -> %s (ownership cleared)\n",
				lc.SourceID, lc.DestinationID, lc.FromStatus, lc.ToStatus); err != nil {
				return err
			}
		}
	}

	if len(data.ReviewCheckpoints) > 0 {
		if _, err := fmt.Fprintln(w, "Review checkpoints:"); err != nil {
			return err
		}
		for _, cp := range data.ReviewCheckpoints {
			if _, err := fmt.Fprintf(w, "  %s -> %s  status=%s ready=%t removed=%t targets=%d\n",
				cp.SourceID, cp.DestinationID, cp.DestinationStatus, cp.Ready, cp.Removed, len(cp.Targets)); err != nil {
				return err
			}
			for _, t := range cp.Targets {
				if _, err := fmt.Fprintf(w, "    [%d] %s -> %s (%s)\n",
					t.Ordinal, t.SourceTargetID, t.DestinationTargetID, t.Reason); err != nil {
					return err
				}
			}
		}
	}

	if len(data.TextDiffs) > 0 {
		if _, err := fmt.Fprintln(w, "Text diffs:"); err != nil {
			return err
		}
		for _, td := range data.TextDiffs {
			if _, err := fmt.Fprintf(w, "  %s:%s (%s -> %s, %d replacement(s)):\n",
				td.OwnerType, td.Field, td.Owner, td.DestinationOwner, td.ReplacementCount); err != nil {
				return err
			}
			if err := writeIndentedBlock(w, "    ", td.Diff); err != nil {
				return err
			}
		}
	}

	if len(data.TextMatches) > 0 {
		if _, err := fmt.Fprintln(w, "Text matches:"); err != nil {
			return err
		}
		for _, m := range data.TextMatches {
			var detail string
			switch m.Action {
			case storage.ImportMatchReplace:
				detail = fmt.Sprintf("%s -> %s (%s)", m.Token, m.Replacement, m.MappedBy)
			case storage.ImportMatchSkipProtected:
				detail = fmt.Sprintf("%s skipped (%s)", m.Token, m.ProtectionReason)
			case storage.ImportMatchSkipLiteral:
				detail = fmt.Sprintf("%s skipped (literal)", m.Token)
			default:
				detail = fmt.Sprintf("%s unchanged (unmapped)", m.Token)
			}
			if m.ResolvesInDestDB {
				detail += fmt.Sprintf(" [resolves in DB: %s]", m.DestDBMatch)
			}
			if m.MatchesNewAllocation {
				detail += fmt.Sprintf(" [matches new: %s]", m.NewAllocationID)
			}
			if _, err := fmt.Fprintf(w, "  %s  %s.%s@%d:%d  %s  | %s\n",
				m.MatchID, m.Owner, m.Field, m.Line, m.Column, detail, m.Snippet); err != nil {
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

	if len(data.Conflicts) > 0 {
		if _, err := fmt.Fprintln(w, "Conflicts:"); err != nil {
			return err
		}
		for _, conflict := range data.Conflicts {
			if _, err := fmt.Fprintf(w, "  [%s] %s\n", conflict.Kind, conflict.Message); err != nil {
				return err
			}
			if conflict.Hint != "" {
				if _, err := fmt.Fprintf(w, "    hint: %s\n", conflict.Hint); err != nil {
					return err
				}
			}
		}
	}

	if data.Applicable && data.PlanToken != "" {
		if _, err := fmt.Fprintf(w, "Apply token: %s\n", data.PlanToken); err != nil {
			return err
		}
	} else {
		if _, err := fmt.Fprintln(w, "Apply token: none (resolve conflicts above before applying)"); err != nil {
			return err
		}
	}
	return nil
}

func writeIndentedBlock(w io.Writer, indent, block string) error {
	for _, line := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		if _, err := fmt.Fprintf(w, "%s%s\n", indent, line); err != nil {
			return err
		}
	}
	return nil
}

type importApplyData struct {
	Mode                   string                           `json:"mode"`
	Applied                bool                             `json:"applied"`
	Replayed               bool                             `json:"replayed"`
	PlanToken              string                           `json:"plan_token"`
	Path                   string                           `json:"path"`
	FileDigest             string                           `json:"file_digest"`
	ExportUUID             string                           `json:"export_uuid"`
	FormatVersion          int                              `json:"format_version"`
	ImportedAt             time.Time                        `json:"imported_at"`
	SourceProject          string                           `json:"source_project"`
	SourceAliases          []string                         `json:"source_aliases"`
	SelectionMode          storage.TransferSelectionMode    `json:"selection_mode"`
	DestinationProject     string                           `json:"destination_project"`
	DestinationProjectID   int64                            `json:"destination_project_id"`
	DestinationAliases     []string                         `json:"destination_aliases"`
	NextPelletNumberBefore int64                            `json:"next_pellet_number_before"`
	NextPelletNumberAfter  int64                            `json:"next_pellet_number_after"`
	Options                storage.ImportResolvedOptions    `json:"options"`
	Counts                 storage.ImportCounts             `json:"counts"`
	IDMap                  []storage.ImportPelletMapping    `json:"id_map"`
	Reservations           []storage.ImportReservation      `json:"reservations"`
	Groups                 []storage.ImportGroupResolution  `json:"groups"`
	Queue                  storage.ImportQueuePlan          `json:"queue"`
	LifecycleChanges       []storage.ImportLifecycleChange  `json:"lifecycle_changes"`
	ReviewCheckpoints      []storage.ImportCheckpointPlan   `json:"review_checkpoints"`
	TextDiffs              []storage.ImportTextDiff         `json:"text_diffs"`
	OmittedReferences      []storage.ImportOmittedReference `json:"omitted_references"`
	Warnings               []string                         `json:"warnings"`
}

func newImportApplyData(result app.ImportApplyResult) importApplyData {
	r := result.Receipt
	opts := r.Options
	opts.RenameGroups = nonNilSlice(opts.RenameGroups)
	opts.UseGroups = nonNilSlice(opts.UseGroups)
	opts.MapRefs = nonNilSlice(opts.MapRefs)
	opts.LiteralMatchIDs = nonNilSlice(opts.LiteralMatchIDs)

	queue := r.Queue
	queue.AppendedOrder = nonNilSlice(queue.AppendedOrder)

	checkpoints := nonNilSlice(r.ReviewCheckpoints)
	for i := range checkpoints {
		checkpoints[i].Targets = nonNilSlice(checkpoints[i].Targets)
	}

	omitted := nonNilSlice(r.OmittedReferences)
	for i := range omitted {
		omitted[i].Tokens = nonNilSlice(omitted[i].Tokens)
		omitted[i].MatchIDs = nonNilSlice(omitted[i].MatchIDs)
	}

	return importApplyData{
		Mode:                   "apply",
		Applied:                true,
		Replayed:               r.Replayed,
		PlanToken:              r.PlanToken,
		Path:                   result.Path,
		FileDigest:             r.FileDigest,
		ExportUUID:             r.ExportUUID,
		FormatVersion:          r.FormatVersion,
		ImportedAt:             r.ImportedAt,
		SourceProject:          r.SourceProject,
		SourceAliases:          nonNilSlice(r.SourceAliases),
		SelectionMode:          r.SelectionMode,
		DestinationProject:     r.DestinationProject,
		DestinationProjectID:   r.DestinationProjectID,
		DestinationAliases:     nonNilSlice(r.DestinationAliases),
		NextPelletNumberBefore: r.NextPelletNumberBefore,
		NextPelletNumberAfter:  r.NextPelletNumberAfter,
		Options:                opts,
		Counts:                 r.Counts,
		IDMap:                  nonNilSlice(r.IDMap),
		Reservations:           nonNilSlice(r.Reservations),
		Groups:                 nonNilSlice(r.Groups),
		Queue:                  queue,
		LifecycleChanges:       nonNilSlice(r.LifecycleChanges),
		ReviewCheckpoints:      checkpoints,
		TextDiffs:              nonNilSlice(r.TextDiffs),
		OmittedReferences:      omitted,
		Warnings:               nonNilSlice(r.Warnings),
	}
}

func (data importApplyData) RenderHuman(w io.Writer) error {
	header := "Import applied"
	if data.Replayed {
		header = "Import replayed (already committed)"
	}
	if _, err := fmt.Fprintf(w, "%s: %d pellets and %d groups from %s into %s\n",
		header, data.Counts.Pellets, data.Counts.Groups, data.SourceProject, data.DestinationProject); err != nil {
		return err
	}
	numbering := "default"
	if data.Options.PreserveNumbers {
		numbering = "preserve-numbers"
	}
	if _, err := fmt.Fprintf(w, "file: %s  (transfer v%d, selection=%s, uuid=%s)\n",
		data.Path, data.FormatVersion, data.SelectionMode, data.ExportUUID); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "numbering: %s  next_pellet_number: %d -> %d  imported_at: %s\n",
		numbering, data.NextPelletNumberBefore, data.NextPelletNumberAfter, data.ImportedAt.UTC().Format("2006-01-02T15:04:05.000Z")); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "destination status: open=%d closed=%d maybe_later=%d  (kind: ordinary=%d review_checkpoint=%d)\n",
		data.Counts.ByDestinationStatus.Open, data.Counts.ByDestinationStatus.Closed, data.Counts.ByDestinationStatus.MaybeLater,
		data.Counts.ByKind.Ordinary, data.Counts.ByKind.ReviewCheckpoint); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "queue: existing_active=%d appended_active=%d closed=%d maybe_later=%d removed_reviews=%d rebalanced=%t\n",
		data.Queue.ExistingActiveCount, data.Queue.AppendedActiveCount, data.Queue.ClosedCount,
		data.Queue.MaybeLaterCount, data.Queue.RemovedReviewCount, data.Queue.RebalanceRequired); err != nil {
		return err
	}

	if len(data.IDMap) > 0 {
		if _, err := fmt.Fprintln(w, "ID map:"); err != nil {
			return err
		}
		for _, m := range data.IDMap {
			line := fmt.Sprintf("  %s -> %s  (%s, %s", m.SourceID, m.DestinationID, m.Kind, m.DestinationStatus)
			if m.SourceStatus != m.DestinationStatus {
				line += fmt.Sprintf(" from %s", m.SourceStatus)
			}
			if m.GroupName != nil {
				line += fmt.Sprintf(", group=%s", *m.GroupName)
			}
			if m.ReviewRemoved {
				line += ", removed"
			}
			line += ")"
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}

	if len(data.Reservations) > 0 {
		if _, err := fmt.Fprintln(w, "Missing target reservations:"); err != nil {
			return err
		}
		for _, r := range data.Reservations {
			if _, err := fmt.Fprintf(w, "  %s -> %s (reserved unused)\n", r.SourceID, r.DestinationID); err != nil {
				return err
			}
		}
	}

	if len(data.Groups) > 0 {
		if _, err := fmt.Fprintln(w, "Groups:"); err != nil {
			return err
		}
		for _, g := range data.Groups {
			line := fmt.Sprintf("  %s -> %s  [%s, members=%d", g.SourceName, g.DestinationName, g.Action, g.MemberCount)
			if g.DestinationGroupID != nil {
				line += fmt.Sprintf(", id=%d", *g.DestinationGroupID)
			}
			if g.Action == storage.ImportGroupUseExisting && g.ExistingRevision != nil {
				line += fmt.Sprintf(", rev=%d", *g.ExistingRevision)
			}
			line += "]"
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}

	if len(data.LifecycleChanges) > 0 {
		if _, err := fmt.Fprintln(w, "Lifecycle changes:"); err != nil {
			return err
		}
		for _, lc := range data.LifecycleChanges {
			if _, err := fmt.Fprintf(w, "  %s -> %s: %s -> %s (ownership cleared)\n",
				lc.SourceID, lc.DestinationID, lc.FromStatus, lc.ToStatus); err != nil {
				return err
			}
		}
	}

	if len(data.ReviewCheckpoints) > 0 {
		if _, err := fmt.Fprintln(w, "Review checkpoints:"); err != nil {
			return err
		}
		for _, cp := range data.ReviewCheckpoints {
			if _, err := fmt.Fprintf(w, "  %s -> %s  status=%s ready=%t removed=%t targets=%d\n",
				cp.SourceID, cp.DestinationID, cp.DestinationStatus, cp.Ready, cp.Removed, len(cp.Targets)); err != nil {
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

	if _, err := fmt.Fprintf(w, "Receipt token: %s\n", data.PlanToken); err != nil {
		return err
	}
	return nil
}
