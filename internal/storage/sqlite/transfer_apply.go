package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

// TransferApplier atomically applies a validated TransferSnapshot and preview
// plan token against an initialized live Pellets SQLite database under a
// BEGIN IMMEDIATE write transaction, storing and replaying durable receipts.
type TransferApplier struct {
	db *sql.DB

	// afterNumberAllocationHook is an internal test-only fault-injection hook
	// executed inside the write transaction immediately after advancing
	// projects.next_pellet_number.
	afterNumberAllocationHook func(ctx context.Context, conn *sql.Conn) error
}

// OpenTransferApplier opens an existing live Pellets SQLite database for
// atomic import apply. It never creates a new database file.
func OpenTransferApplier(ctx context.Context, databasePath string) (*TransferApplier, error) {
	if databasePath == "" {
		return nil, domain.NewError(domain.NotFound, "database_not_found", "no Pellets database path was provided", nil)
	}
	info, err := os.Stat(databasePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, domain.NewError(
				domain.NotFound,
				"database_not_found",
				"no Pellets database was found at the destination path; initialize and register the destination project first",
				map[string]any{"path": databasePath},
			)
		}
		return nil, domain.WrapError(domain.Storage, "database_open_failed", "could not inspect destination database", nil, err)
	}
	if info.IsDir() {
		return nil, domain.NewError(domain.Storage, "database_open_failed", "destination database path is a directory", map[string]any{"path": databasePath})
	}

	db, err := Open(ctx, databasePath)
	if err != nil {
		return nil, err
	}
	return &TransferApplier{db: db}, nil
}

func (applier *TransferApplier) Close() error { return applier.db.Close() }

// ApplyImport revalidates snapshot and options under BEGIN IMMEDIATE, replays
// any previously committed receipt for planToken, rejects stale plans or
// altered content under a committed export UUID, and commits allocations,
// reservations, groups, pellets, checkpoint targets, removed-review markers,
// FTS5 index rows, and the durable replay receipt in one atomic transaction.
func (applier *TransferApplier) ApplyImport(
	ctx context.Context,
	projectSelector storage.ExportProjectSelector,
	snapshot storage.TransferSnapshot,
	options storage.ImportOptions,
	planToken string,
) (storage.ImportReceipt, error) {
	if err := ValidateTransferSnapshot(snapshot); err != nil {
		return storage.ImportReceipt{}, err
	}
	if snapshot.Digest == "" {
		return storage.ImportReceipt{}, invalidTransferData("transfer snapshot digest is required")
	}
	planToken = strings.TrimSpace(planToken)
	if planToken == "" {
		return storage.ImportReceipt{}, domain.NewError(
			domain.Usage,
			"missing_apply_token",
			"--apply requires a non-empty plan token from pl import FILE",
			nil,
		)
	}
	if options.LiteralRefs && len(options.LiteralMatchIDs) > 0 {
		return storage.ImportReceipt{}, domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--literal-refs and --literal are mutually exclusive",
			map[string]any{"flags": []string{"--literal-refs", "--literal"}},
		)
	}
	if options.LiteralRefs && len(options.MapRefs) > 0 {
		return storage.ImportReceipt{}, domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--literal-refs and --map-ref are mutually exclusive",
			map[string]any{"flags": []string{"--literal-refs", "--map-ref"}},
		)
	}

	conn, err := applier.db.Conn(ctx)
	if err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("open import apply connection", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("begin import apply transaction", err)
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	projectID, canonicalCode, _, err := resolveExportProject(ctx, conn, projectSelector)
	if err != nil {
		return storage.ImportReceipt{}, err
	}

	// 1. Reject altered content under an already-committed export UUID in this
	// destination project before anything else.
	priorCount, priorDigest, latestToken, err := loadPriorImportState(ctx, conn, projectID, snapshot.Manifest.ExportUUID)
	if err != nil {
		return storage.ImportReceipt{}, err
	}
	if priorCount > 0 && priorDigest != snapshot.Digest {
		return storage.ImportReceipt{}, importUUIDDigestMismatchError(
			snapshot.Manifest.ExportUUID, canonicalCode, priorDigest, snapshot.Digest,
		)
	}

	// 2. Check for an exact replay of a previously committed plan token.
	stored, found, err := loadImportReceiptByToken(ctx, conn, projectID, planToken)
	if err != nil {
		return storage.ImportReceipt{}, err
	}
	if found {
		if stored.ExportUUID != snapshot.Manifest.ExportUUID {
			return storage.ImportReceipt{}, importTokenMismatchError(
				"apply token belongs to a different transfer export",
				map[string]any{
					"plan_token":          planToken,
					"destination_project": canonicalCode,
					"export_uuid":         snapshot.Manifest.ExportUUID,
					"committed_uuid":      stored.ExportUUID,
				},
			)
		}
		if stored.FileDigest != snapshot.Digest {
			return storage.ImportReceipt{}, importUUIDDigestMismatchError(
				snapshot.Manifest.ExportUUID, canonicalCode, stored.FileDigest, snapshot.Digest,
			)
		}
		if err := verifyReplayOptionsMatch(ctx, conn, projectID, snapshot, options, stored.Options, stored.Receipt); err != nil {
			return storage.ImportReceipt{}, err
		}
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("finish replayed import transaction", err)
		}
		committed = true
		receipt := stored.Receipt
		receipt.Replayed = true
		return receipt, nil
	}

	// 3. Reject a fresh apply of an already-imported UUID unless --copy-again
	// was explicitly requested and planned.
	if priorCount > 0 && !options.CopyAgain {
		return storage.ImportReceipt{}, importAlreadyAppliedError(
			snapshot.Manifest.ExportUUID, canonicalCode, priorCount, latestToken,
		)
	}

	// 4. Rebuild the deterministic plan against the authoritative write-locked
	// destination state and verify the plan token matches exactly.
	destState, err := ReadImportDestinationState(ctx, conn, projectSelector, snapshot, options)
	if err != nil {
		return storage.ImportReceipt{}, err
	}
	plan, err := BuildImportPlan(snapshot, destState, options)
	if err != nil {
		return storage.ImportReceipt{}, err
	}
	if !plan.Applicable {
		return storage.ImportReceipt{}, staleImportPlanError(
			"import plan is no longer applicable because blocking conflicts exist; run a new preview",
			map[string]any{
				"destination_project": plan.DestinationProject,
				"provided_token":      planToken,
				"conflicts":           plan.Conflicts,
				"hint":                "re-run pl import FILE without --apply to inspect conflicts and obtain a new apply token",
			},
		)
	}
	if plan.PlanToken != planToken {
		return storage.ImportReceipt{}, staleImportPlanError(
			"import plan is stale because the destination state or options changed since preview; run a new preview",
			map[string]any{
				"destination_project": plan.DestinationProject,
				"provided_token":      planToken,
				"hint":                "re-run pl import FILE with the intended options to inspect the updated plan and obtain a new apply token",
			},
		)
	}

	// 5. Capture import timestamp and apply every mutation atomically.
	importNow, err := captureJulianTimestamp(ctx, conn)
	if err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("capture import timestamp", err)
	}
	importedAt, err := julianToTimestamp(ctx, conn, importNow)
	if err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("format import timestamp", err)
	}

	// 6. Advance next_pellet_number first so reservation triggers observe the
	// allocated ceiling.
	if _, err := conn.ExecContext(ctx, `
		UPDATE projects
		SET next_pellet_number = ?,
		    updated_at = MAX(updated_at, ?)
		WHERE project_id = ?`,
		plan.NextPelletNumberAfter, importNow, plan.DestinationProjectID,
	); err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("advance destination pellet counter", err)
	}

	if applier.afterNumberAllocationHook != nil {
		if err := applier.afterNumberAllocationHook(ctx, conn); err != nil {
			return storage.ImportReceipt{}, err
		}
	}

	// 7. Record reserved unused numbers for purged (missing) review targets.
	for _, r := range plan.Reservations {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO transfer_reserved_target_numbers(project_id, number)
			VALUES (?, ?)`,
			plan.DestinationProjectID, r.DestinationNumber,
		); err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("reserve missing review target number", err)
		}
	}

	// 8. Create new/renamed groups at revision 1; leave reused groups untouched.
	groupNameByKey := make(map[int64]string, len(plan.Groups))
	appliedGroups := make([]storage.ImportGroupResolution, len(plan.Groups))
	for i, g := range plan.Groups {
		groupNameByKey[g.GroupKey] = g.DestinationName
		applied := g
		switch g.Action {
		case storage.ImportGroupCreate, storage.ImportGroupRename:
			res, err := conn.ExecContext(ctx, `
				INSERT INTO groups(project_id, name, context, revision, created_at, updated_at)
				VALUES (?, ?, ?, 1, ?, ?)`,
				plan.DestinationProjectID, g.DestinationName, g.RewrittenContext, importNow, importNow,
			)
			if err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("create imported group", err)
			}
			groupID, err := res.LastInsertId()
			if err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("read created group identity", err)
			}
			applied.DestinationGroupID = &groupID
		case storage.ImportGroupUseExisting:
			if g.ExistingGroupID != nil {
				id := *g.ExistingGroupID
				applied.DestinationGroupID = &id
			}
		default:
			return storage.ImportReceipt{}, importApplyStorageError("apply group resolution", fmt.Errorf("unexpected group action %q", g.Action))
		}
		appliedGroups[i] = applied
	}

	// 9. Rebalance active queue if needed and compute appended tail priorities
	// in exact source active_rank order.
	priorityByDestNum := make(map[int64]int64, len(plan.Queue.AppendedOrder))
	if len(plan.Queue.AppendedOrder) > 0 {
		if plan.Queue.RebalanceRequired {
			if err := compactActivePelletPriorities(ctx, conn, plan.DestinationProjectID, len(plan.Queue.AppendedOrder)); err != nil {
				return storage.ImportReceipt{}, err
			}
		}
		var maxPriority sql.NullInt64
		if err := conn.QueryRowContext(ctx, `
			SELECT MAX(priority)
			FROM pellets
			WHERE project_id = ? AND priority IS NOT NULL`,
			plan.DestinationProjectID,
		).Scan(&maxPriority); err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("read destination active tail priority", err)
		}
		base := int64(0)
		if maxPriority.Valid {
			base = maxPriority.Int64
		}
		stride := int64(domain.PelletPriorityStride)
		destNumByDestID := make(map[string]int64, len(plan.IDMap))
		for _, m := range plan.IDMap {
			destNumByDestID[m.DestinationID] = m.DestinationNumber
		}
		for i, item := range plan.Queue.AppendedOrder {
			destNum, ok := destNumByDestID[item.DestinationID]
			if !ok {
				return storage.ImportReceipt{}, importApplyStorageError("resolve queue item destination number", fmt.Errorf("unknown destination ID %q", item.DestinationID))
			}
			step := int64(i+1) * stride
			if base > math.MaxInt64-step {
				return storage.ImportReceipt{}, domain.NewError(
					domain.Conflict,
					"priority_conflict",
					"the active pellet priority range is exhausted",
					map[string]any{"project_id": plan.DestinationProjectID},
				)
			}
			priorityByDestNum[destNum] = base + step
		}
	}

	// 10. Insert all planned pellets (cleared ownership, implementation_revision = 1)
	// and update pellets_fts in the same transaction.
	pelletUpdatedJulian := make(map[int64]float64, len(plan.PlannedPellets))
	for _, pp := range plan.PlannedPellets {
		createdJulian, err := timestampToJulian(ctx, conn, pp.Source.CreatedAt)
		if err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("convert pellet created_at", err)
		}
		var updatedJulian float64
		if pp.Source.UpdatedAt.Equal(pp.Source.CreatedAt) {
			updatedJulian = createdJulian
		} else {
			updatedJulian, err = timestampToJulian(ctx, conn, pp.Source.UpdatedAt)
			if err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("convert pellet updated_at", err)
			}
		}
		if updatedJulian < createdJulian {
			updatedJulian = createdJulian
		}
		if updatedJulian < importNow {
			updatedJulian = importNow
		}
		pelletUpdatedJulian[pp.DestinationNumber] = updatedJulian

		var completedVal any
		if pp.DestinationStatus == domain.PelletClosed {
			if pp.Source.CompletedAt == nil {
				return storage.ImportReceipt{}, invalidTransferData(fmt.Sprintf("closed pellet %d is missing completed_at", pp.Source.SourceNumber))
			}
			completedJulian, err := timestampToJulian(ctx, conn, *pp.Source.CompletedAt)
			if err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("convert pellet completed_at", err)
			}
			if completedJulian < createdJulian {
				completedJulian = createdJulian
			}
			completedVal = completedJulian
		}

		var groupName *string
		if pp.DestinationGroup != nil {
			name, ok := groupNameByKey[*pp.DestinationGroup]
			if !ok {
				return storage.ImportReceipt{}, importApplyStorageError("resolve pellet group name", fmt.Errorf("missing group key %d", *pp.DestinationGroup))
			}
			groupName = &name
		}

		var priorityPtr *int64
		if pp.DestinationStatus == domain.PelletOpen {
			prio, ok := priorityByDestNum[pp.DestinationNumber]
			if !ok {
				return storage.ImportReceipt{}, importApplyStorageError("resolve imported pellet priority", fmt.Errorf("missing priority for destination number %d", pp.DestinationNumber))
			}
			priorityPtr = &prio
		}

		res, err := conn.ExecContext(ctx, `
			INSERT INTO pellets(
				project_id, workspace_id, number, title, description, external_id,
				group_id, status, priority, created_at, updated_at, completed_at,
				kind, implementation_revision, model, reasoning_effort
			) VALUES (?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			plan.DestinationProjectID,
			pp.DestinationNumber,
			pp.RewrittenTitle,
			pp.RewrittenDesc,
			nullableTextValue(pp.Source.ExternalID),
			nullableTextValue(groupName),
			pp.DestinationStatus,
			nullableInt64Value(priorityPtr),
			createdJulian,
			updatedJulian,
			completedVal,
			pp.Source.Kind,
			nullableTextValue(pp.Source.Model),
			nullableTextValue(pp.Source.ReasoningEffort),
		)
		if err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("insert imported pellet", err)
		}
		rowID, err := res.LastInsertId()
		if err != nil {
			return storage.ImportReceipt{}, importApplyStorageError("read imported pellet row identity", err)
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO pellets_fts(rowid, title, description, external_id)
			VALUES (?, ?, ?, ?)`,
			rowID, pp.RewrittenTitle, pp.RewrittenDesc, nullableTextValue(pp.Source.ExternalID),
		); err != nil {
			return storage.ImportReceipt{}, pelletFTSError("index imported pellet", err)
		}
	}

	// 11. Insert remapped review checkpoint targets and removed-review markers.
	for _, cp := range plan.ReviewCheckpoints {
		for _, t := range cp.Targets {
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO review_checkpoint_targets(
					project_id, checkpoint_number, target_number, ordinal,
					selected_reference, title, description, external_id, group_id
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				plan.DestinationProjectID,
				cp.DestinationNumber,
				t.DestinationTargetNumber,
				t.Ordinal,
				t.DestinationSelectedReference,
				t.RewrittenTitle,
				t.RewrittenDescription,
				nullableTextValue(t.ExternalID),
				nullableTextValue(t.GroupName),
			); err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("insert imported review checkpoint target", err)
			}
		}
		if cp.Removed {
			removedAt := pelletUpdatedJulian[cp.DestinationNumber]
			if removedAt == 0 {
				removedAt = importNow
			}
			if _, err := conn.ExecContext(ctx, `
				INSERT INTO review_checkpoint_removals(
					project_id, checkpoint_number, previous_number, next_number,
					original_priority, removed_at
				) VALUES (?, ?, NULL, NULL, ?, ?)`,
				plan.DestinationProjectID,
				cp.DestinationNumber,
				int64(math.MaxInt64),
				removedAt,
			); err != nil {
				return storage.ImportReceipt{}, importApplyStorageError("record imported removed review checkpoint", err)
			}
		}
	}

	// 12. Persist the durable replay receipt in the same transaction.
	receipt := storage.ImportReceipt{
		Version:                1,
		Replayed:               false,
		ExportUUID:             plan.ExportUUID,
		FileDigest:             plan.FileDigest,
		PlanToken:              plan.PlanToken,
		FormatVersion:          plan.FormatVersion,
		ImportedAt:             importedAt,
		SourceProject:          plan.SourceProject,
		SourceAliases:          append([]string(nil), plan.SourceAliases...),
		SelectionMode:          plan.SelectionMode,
		DestinationDatabaseID:  plan.DestinationDatabaseID,
		DestinationProject:     plan.DestinationProject,
		DestinationProjectID:   plan.DestinationProjectID,
		DestinationAliases:     append([]string(nil), plan.DestinationAliases...),
		NextPelletNumberBefore: plan.NextPelletNumberBefore,
		NextPelletNumberAfter:  plan.NextPelletNumberAfter,
		Options:                plan.Options,
		Counts:                 plan.Counts,
		IDMap:                  plan.IDMap,
		Reservations:           plan.Reservations,
		Groups:                 appliedGroups,
		Queue:                  plan.Queue,
		LifecycleChanges:       plan.LifecycleChanges,
		ReviewCheckpoints:      plan.ReviewCheckpoints,
		TextDiffs:              plan.TextDiffs,
		OmittedReferences:      plan.OmittedReferences,
		Warnings:               plan.Warnings,
	}

	optionsJSON, err := json.Marshal(plan.Options)
	if err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("encode import receipt options", err)
	}
	receiptJSON, err := json.Marshal(receipt)
	if err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("encode import receipt", err)
	}

	if _, err := conn.ExecContext(ctx, `
		INSERT INTO transfer_import_receipts(
			project_id, export_uuid, file_digest, plan_token, copy_again,
			options_json, receipt_json, imported_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		plan.DestinationProjectID,
		plan.ExportUUID,
		plan.FileDigest,
		plan.PlanToken,
		boolInt(plan.Options.CopyAgain),
		string(optionsJSON),
		string(receiptJSON),
		importNow,
	); err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("store import receipt", err)
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return storage.ImportReceipt{}, importApplyStorageError("commit import transaction", err)
	}
	committed = true
	return receipt, nil
}

type storedImportReceipt struct {
	ExportUUID string
	FileDigest string
	PlanToken  string
	Options    storage.ImportResolvedOptions
	Receipt    storage.ImportReceipt
}

func loadPriorImportState(
	ctx context.Context,
	conn *sql.Conn,
	projectID int64,
	exportUUID string,
) (int, string, string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT file_digest, plan_token
		FROM transfer_import_receipts
		WHERE project_id = ? AND export_uuid = ?
		ORDER BY receipt_id ASC`,
		projectID, exportUUID,
	)
	if err != nil {
		return 0, "", "", importStorageError("read prior import receipts", err)
	}
	defer rows.Close()

	var count int
	var digest string
	var latestToken string
	for rows.Next() {
		var rowDigest, rowToken string
		if err := rows.Scan(&rowDigest, &rowToken); err != nil {
			return 0, "", "", importStorageError("scan prior import receipt", err)
		}
		if count == 0 {
			digest = rowDigest
		} else if rowDigest != digest {
			return 0, "", "", importStorageError("verify prior import receipt digests", fmt.Errorf("inconsistent digests stored for export UUID %s", exportUUID))
		}
		latestToken = rowToken
		count++
	}
	if err := rows.Err(); err != nil {
		return 0, "", "", importStorageError("read prior import receipts", err)
	}
	return count, digest, latestToken, nil
}

func loadImportReceiptByToken(
	ctx context.Context,
	conn *sql.Conn,
	projectID int64,
	planToken string,
) (storedImportReceipt, bool, error) {
	var out storedImportReceipt
	var optionsRaw, receiptRaw string
	err := conn.QueryRowContext(ctx, `
		SELECT export_uuid, file_digest, plan_token, options_json, receipt_json
		FROM transfer_import_receipts
		WHERE project_id = ? AND plan_token = ?`,
		projectID, planToken,
	).Scan(&out.ExportUUID, &out.FileDigest, &out.PlanToken, &optionsRaw, &receiptRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return storedImportReceipt{}, false, nil
	}
	if err != nil {
		return storedImportReceipt{}, false, importApplyStorageError("read committed import receipt", err)
	}
	if err := json.Unmarshal([]byte(optionsRaw), &out.Options); err != nil {
		return storedImportReceipt{}, false, importApplyStorageError("decode committed import receipt options", err)
	}
	if err := json.Unmarshal([]byte(receiptRaw), &out.Receipt); err != nil {
		return storedImportReceipt{}, false, importApplyStorageError("decode committed import receipt", err)
	}
	if out.Receipt.Version != 1 || out.Receipt.DestinationProjectID != projectID || out.Receipt.PlanToken != planToken {
		return storedImportReceipt{}, false, importApplyStorageError("validate committed import receipt", errors.New("stored import receipt metadata is inconsistent"))
	}
	return out, true, nil
}

func verifyReplayOptionsMatch(
	ctx context.Context,
	conn *sql.Conn,
	projectID int64,
	snapshot storage.TransferSnapshot,
	options storage.ImportOptions,
	stored storage.ImportResolvedOptions,
	storedReceipt storage.ImportReceipt,
) error {
	if options.PreserveNumbers != stored.PreserveNumbers ||
		options.CopyAgain != stored.CopyAgain ||
		options.LiteralRefs != stored.LiteralRefs ||
		options.KeepUnmapped != stored.KeepUnmapped {
		return importTokenMismatchError("apply token was already committed with different import flags", map[string]any{
			"plan_token":          storedReceipt.PlanToken,
			"destination_project": storedReceipt.DestinationProject,
		})
	}

	renames, err := canonicalizeGroupRulesForReplay(options.RenameGroups, "--rename-group")
	if err != nil {
		return err
	}
	uses, err := canonicalizeGroupRulesForReplay(options.UseGroups, "--use-group")
	if err != nil {
		return err
	}
	renameSet := make(map[string]bool, len(renames))
	for _, r := range renames {
		renameSet[r.Source] = true
	}
	for _, u := range uses {
		if renameSet[u.Source] {
			return domain.NewError(
				domain.Usage,
				"conflicting_group_rule",
				fmt.Sprintf("incoming group %q cannot specify both --rename-group and --use-group", u.Source),
				map[string]any{"group": u.Source},
			)
		}
	}
	if !slices.Equal(renames, stored.RenameGroups) || !slices.Equal(uses, stored.UseGroups) {
		return importTokenMismatchError("apply token was already committed with different group resolution rules", map[string]any{
			"plan_token":          storedReceipt.PlanToken,
			"destination_project": storedReceipt.DestinationProject,
		})
	}

	literalSet := make(map[string]bool, len(options.LiteralMatchIDs))
	literals := make([]string, 0, len(options.LiteralMatchIDs))
	for _, id := range options.LiteralMatchIDs {
		if id == "" {
			return domain.NewError(domain.Usage, "invalid_match_id", "literal match ID must not be empty", nil)
		}
		if !literalSet[id] {
			literalSet[id] = true
			literals = append(literals, id)
		}
	}
	slices.Sort(literals)
	if !slices.Equal(literals, stored.LiteralMatchIDs) {
		return importTokenMismatchError("apply token was already committed with different --literal match IDs", map[string]any{
			"plan_token":          storedReceipt.PlanToken,
			"destination_project": storedReceipt.DestinationProject,
		})
	}

	sourceCodes := make(map[string]bool, 1+len(snapshot.Aliases))
	sourceCodes[snapshot.Manifest.SourceCode] = true
	for _, alias := range snapshot.Aliases {
		sourceCodes[alias] = true
	}
	destHistoricalCodes := make(map[string]bool, 1+len(storedReceipt.DestinationAliases))
	destHistoricalCodes[storedReceipt.DestinationProject] = true
	for _, alias := range storedReceipt.DestinationAliases {
		destHistoricalCodes[alias] = true
	}

	type numPair struct {
		src int64
		dst int64
	}
	mapBySource := make(map[int64]int64, len(options.MapRefs))
	for _, rule := range options.MapRefs {
		if !sourceCodes[rule.Old.ProjectCode] {
			return importTokenMismatchError("apply token was already committed with different --map-ref rules", map[string]any{
				"plan_token":          storedReceipt.PlanToken,
				"destination_project": storedReceipt.DestinationProject,
			})
		}
		destMatches := destHistoricalCodes[rule.Existing.ProjectCode]
		if !destMatches {
			target, found, err := lookupProjectCodeTarget(ctx, conn, rule.Existing.ProjectCode)
			if err != nil {
				return err
			}
			destMatches = found && target.ProjectID == projectID
		}
		if !destMatches {
			return importTokenMismatchError("apply token was already committed with different --map-ref rules", map[string]any{
				"plan_token":          storedReceipt.PlanToken,
				"destination_project": storedReceipt.DestinationProject,
			})
		}
		if prev, dup := mapBySource[rule.Old.Number]; dup && prev != rule.Existing.Number {
			return domain.NewError(
				domain.Usage,
				"conflicting_map_ref",
				fmt.Sprintf("conflicting --map-ref rules for source pellet %s", domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: rule.Old.Number}.String()),
				nil,
			)
		}
		mapBySource[rule.Old.Number] = rule.Existing.Number
	}

	gotPairs := make([]numPair, 0, len(mapBySource))
	for src, dst := range mapBySource {
		gotPairs = append(gotPairs, numPair{src: src, dst: dst})
	}
	slices.SortFunc(gotPairs, func(a, b numPair) int {
		if a.src < b.src {
			return -1
		}
		if a.src > b.src {
			return 1
		}
		return 0
	})

	wantPairs := make([]numPair, len(stored.MapRefs))
	for i, mr := range stored.MapRefs {
		wantPairs[i] = numPair{src: mr.SourceNumber, dst: mr.DestinationNumber}
	}
	if !slices.Equal(gotPairs, wantPairs) {
		return importTokenMismatchError("apply token was already committed with different --map-ref rules", map[string]any{
			"plan_token":          storedReceipt.PlanToken,
			"destination_project": storedReceipt.DestinationProject,
		})
	}
	return nil
}

func canonicalizeGroupRulesForReplay(rules []storage.ImportGroupRule, flagName string) ([]storage.ImportGroupRule, error) {
	bySource := make(map[string]string, len(rules))
	for _, rule := range rules {
		if err := storage.ValidateGroupName(rule.Source); err != nil {
			return nil, err
		}
		if err := storage.ValidateGroupName(rule.Target); err != nil {
			return nil, err
		}
		if _, dup := bySource[rule.Source]; dup {
			return nil, domain.NewError(
				domain.Usage,
				"conflicting_group_rule",
				fmt.Sprintf("incoming group %q has multiple %s rules", rule.Source, flagName),
				map[string]any{"group": rule.Source},
			)
		}
		bySource[rule.Source] = rule.Target
	}
	out := make([]storage.ImportGroupRule, 0, len(bySource))
	for src, dst := range bySource {
		out = append(out, storage.ImportGroupRule{Source: src, Target: dst})
	}
	slices.SortFunc(out, func(a, b storage.ImportGroupRule) int {
		return strings.Compare(a.Source, b.Source)
	})
	return out, nil
}

// compactActivePelletPriorities rebalances all existing active pellets in
// projectID to 1*stride, 2*stride, ..., N*stride while preserving their exact
// (priority, number) order and never violating the unique active priority index
// or touching updated_at/implementation_revision.
func compactActivePelletPriorities(ctx context.Context, conn *sql.Conn, projectID int64, incomingCount int) error {
	rows, err := conn.QueryContext(ctx, `
		SELECT rowid, priority
		FROM pellets
		WHERE project_id = ? AND priority IS NOT NULL
		ORDER BY priority ASC, number ASC`,
		projectID,
	)
	if err != nil {
		return importApplyStorageError("read active pellets for rebalance", err)
	}
	defer rows.Close()

	type activeRow struct {
		rowID    int64
		priority int64
	}
	var existing []activeRow
	for rows.Next() {
		var r activeRow
		if err := rows.Scan(&r.rowID, &r.priority); err != nil {
			return importApplyStorageError("scan active pellet for rebalance", err)
		}
		existing = append(existing, r)
	}
	if err := rows.Err(); err != nil {
		return importApplyStorageError("read active pellets for rebalance", err)
	}
	if len(existing) == 0 {
		return nil
	}

	stride := int64(domain.PelletPriorityStride)
	total := int64(len(existing)) + int64(incomingCount)
	if total > math.MaxInt64/stride {
		return priorityRebalanceOverflow(projectID)
	}

	// Both existing[i].priority and target[i] = (i+1)*stride are strictly
	// increasing. Updating rows moving downward (target < current) left-to-right
	// and then rows moving upward (target > current) right-to-left is guaranteed
	// never to collide on pellets_active_priority_idx.
	for i, row := range existing {
		target := int64(i+1) * stride
		if target < row.priority {
			if _, err := conn.ExecContext(ctx, `UPDATE pellets SET priority = ? WHERE rowid = ?`, target, row.rowID); err != nil {
				return importApplyStorageError("compact active pellet priority downward", err)
			}
		}
	}
	for i := len(existing) - 1; i >= 0; i-- {
		row := existing[i]
		target := int64(i+1) * stride
		if target > row.priority {
			if _, err := conn.ExecContext(ctx, `UPDATE pellets SET priority = ? WHERE rowid = ?`, target, row.rowID); err != nil {
				return importApplyStorageError("compact active pellet priority upward", err)
			}
		}
	}
	return nil
}

func timestampToJulian(ctx context.Context, conn *sql.Conn, t time.Time) (float64, error) {
	var j sql.NullFloat64
	text := formatTransferTimestamp(t)
	if err := conn.QueryRowContext(ctx, "SELECT julianday(?)", text).Scan(&j); err != nil {
		return 0, err
	}
	if !j.Valid {
		return 0, fmt.Errorf("could not convert timestamp %q to Julian day", text)
	}
	return j.Float64, nil
}

func julianToTimestamp(ctx context.Context, conn *sql.Conn, julian float64) (time.Time, error) {
	var text string
	if err := conn.QueryRowContext(ctx, "SELECT strftime('%Y-%m-%dT%H:%M:%fZ', ?)", julian).Scan(&text); err != nil {
		return time.Time{}, err
	}
	return parseProjectTimestamp("imported_at", text)
}

func importUUIDDigestMismatchError(exportUUID, destCode, storedDigest, actualDigest string) error {
	return domain.NewError(
		domain.Conflict,
		"import_uuid_digest_mismatch",
		fmt.Sprintf(
			"transfer export %s was already committed to project %q with different file contents",
			exportUUID, destCode,
		),
		map[string]any{
			"export_uuid":         exportUUID,
			"destination_project": destCode,
			"committed_digest":    storedDigest,
			"file_digest":         actualDigest,
		},
	)
}

func importAlreadyAppliedError(exportUUID, destCode string, priorCount int, latestToken string) error {
	return domain.NewError(
		domain.Conflict,
		"import_already_applied",
		fmt.Sprintf(
			"transfer export %s has already been imported into project %q (%d prior import(s)); run a new preview with --copy-again for a fresh copy or retry the original apply token",
			exportUUID, destCode, priorCount,
		),
		map[string]any{
			"export_uuid":         exportUUID,
			"destination_project": destCode,
			"prior_import_count":  priorCount,
			"latest_plan_token":   latestToken,
			"hint":                "re-run pl import FILE --copy-again to preview a fresh copy, or retry the original --apply TOKEN to retrieve the original receipt",
		},
	)
}

func importTokenMismatchError(message string, details map[string]any) error {
	return domain.NewError(domain.Conflict, "import_token_mismatch", message, details)
}

func staleImportPlanError(message string, details map[string]any) error {
	return domain.NewError(domain.Conflict, "stale_import_plan", message, details)
}

func importApplyStorageError(action string, err error) error {
	if stable := stableDatabaseError(action, err); stable != nil {
		return stable
	}
	return domain.WrapError(
		domain.Storage,
		"import_apply_failed",
		"could not apply import transaction",
		nil,
		fmt.Errorf("%s: %w", action, err),
	)
}
