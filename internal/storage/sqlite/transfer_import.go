package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

// TransferImporter plans read-only imports against a live Pellets SQLite
// database without mutating it, bootstrapping it, or triggering recovery.
type TransferImporter struct {
	db *sql.DB
}

// OpenTransferImporter opens a live Pellets SQLite database strictly read-only
// (mode=ro, query_only=ON, trusted_schema=OFF) and verifies schema/integrity
// without modifying any database, WAL, or journal bytes.
func OpenTransferImporter(ctx context.Context, databasePath string) (*TransferImporter, error) {
	latest, err := validateMigrations(migrations)
	if err != nil {
		return nil, migrationError(err)
	}
	if latest != LatestSchemaVersion {
		return nil, migrationError(fmt.Errorf(
			"latest embedded migration is %d, but LatestSchemaVersion is %d",
			latest, LatestSchemaVersion,
		))
	}

	db, err := openLiveExportDB(ctx, databasePath, latest)
	if err != nil {
		return nil, err
	}
	return &TransferImporter{db: db}, nil
}

func (importer *TransferImporter) Close() error { return importer.db.Close() }

// PlanImport reads one consistent destination snapshot in a deferred read
// transaction and returns a deterministic, read-only import preview.
func (importer *TransferImporter) PlanImport(
	ctx context.Context,
	projectSelector storage.ExportProjectSelector,
	snapshot storage.TransferSnapshot,
	options storage.ImportOptions,
) (storage.ImportPlan, error) {
	if err := ValidateTransferSnapshot(snapshot); err != nil {
		return storage.ImportPlan{}, err
	}
	if snapshot.Digest == "" {
		return storage.ImportPlan{}, invalidTransferData("transfer snapshot digest is required")
	}

	conn, err := importer.db.Conn(ctx)
	if err != nil {
		return storage.ImportPlan{}, importStorageError("open import preview connection", err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return storage.ImportPlan{}, importStorageError("begin import preview snapshot", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()

	destState, err := ReadImportDestinationState(ctx, conn, projectSelector, snapshot, options)
	if err != nil {
		return storage.ImportPlan{}, err
	}

	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return storage.ImportPlan{}, importStorageError("finish import preview snapshot", err)
	}

	return BuildImportPlan(snapshot, destState, options)
}

// ReadImportDestinationState loads all destination project, group, queue, and
// referenced-row facts needed for import planning inside the caller's active
// SQLite transaction (read-only preview or BEGIN IMMEDIATE apply).
func ReadImportDestinationState(
	ctx context.Context,
	conn *sql.Conn,
	projectSelector storage.ExportProjectSelector,
	snapshot storage.TransferSnapshot,
	options storage.ImportOptions,
) (storage.ImportDestinationState, error) {
	var databaseID string
	if err := conn.QueryRowContext(ctx, `
		SELECT value
		FROM application_metadata
		WHERE key = 'database_id'`).Scan(&databaseID); err != nil {
		return storage.ImportDestinationState{}, importStorageError("read destination database identity", err)
	}
	if strings.TrimSpace(databaseID) == "" {
		return storage.ImportDestinationState{}, importStorageError("read destination database identity", errors.New("database_id is empty"))
	}

	projectID, canonicalCode, nextNumber, err := resolveExportProject(ctx, conn, projectSelector)
	if err != nil {
		return storage.ImportDestinationState{}, err
	}
	aliases, err := loadExportAliases(ctx, conn, projectID)
	if err != nil {
		return storage.ImportDestinationState{}, err
	}
	groups, err := loadDestinationGroups(ctx, conn, projectID)
	if err != nil {
		return storage.ImportDestinationState{}, err
	}

	var existingPelletCount, existingActiveCount int
	var maxPriority sql.NullInt64
	if err := conn.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       COALESCE(SUM(CASE WHEN status IN ('open', 'in_progress') THEN 1 ELSE 0 END), 0),
		       MAX(CASE WHEN priority IS NOT NULL THEN priority END)
		FROM pellets
		WHERE project_id = ?`, projectID).Scan(&existingPelletCount, &existingActiveCount, &maxPriority); err != nil {
		return storage.ImportDestinationState{}, importStorageError("read destination queue counts", err)
	}
	var maxPriorityPtr *int64
	if maxPriority.Valid {
		v := maxPriority.Int64
		maxPriorityPtr = &v
	}

	// Gather every project code whose destination-DB identity we need to check.
	codesToResolve := make(map[string]bool)
	codesToResolve[canonicalCode] = true
	for _, a := range aliases {
		codesToResolve[a] = true
	}
	codesToResolve[snapshot.Manifest.SourceCode] = true
	for _, a := range snapshot.Aliases {
		codesToResolve[a] = true
	}
	for _, rule := range options.MapRefs {
		if rule.Existing.ProjectCode != "" {
			codesToResolve[rule.Existing.ProjectCode] = true
		}
	}

	codeToProject := make(map[string]storage.ImportCodeTarget, len(codesToResolve))
	sortedCodes := make([]string, 0, len(codesToResolve))
	for code := range codesToResolve {
		sortedCodes = append(sortedCodes, code)
	}
	slices.Sort(sortedCodes)
	for _, code := range sortedCodes {
		if domain.ValidateProjectCode(code) != nil {
			continue
		}
		target, found, lookupErr := lookupProjectCodeTarget(ctx, conn, code)
		if lookupErr != nil {
			return storage.ImportDestinationState{}, lookupErr
		}
		if found {
			codeToProject[code] = target
		}
	}

	// Collect all live pellet keys to fetch: explicit --map-ref targets plus any
	// omitted source reference spellings that resolve to a project in this DB.
	keysToLoad := make(map[storage.ImportPelletKey]bool)
	for _, rule := range options.MapRefs {
		if target, ok := codeToProject[rule.Existing.ProjectCode]; ok {
			keysToLoad[storage.ImportPelletKey{ProjectID: target.ProjectID, Number: rule.Existing.Number}] = true
		}
	}
	for _, ref := range collectOmittedSpellings(snapshot) {
		if target, ok := codeToProject[ref.ProjectCode]; ok {
			keysToLoad[storage.ImportPelletKey{ProjectID: target.ProjectID, Number: ref.Number}] = true
		}
	}

	livePellets := make(map[storage.ImportPelletKey]storage.ImportReferencedPellet, len(keysToLoad))
	sortedKeys := make([]storage.ImportPelletKey, 0, len(keysToLoad))
	for k := range keysToLoad {
		sortedKeys = append(sortedKeys, k)
	}
	slices.SortFunc(sortedKeys, func(a, b storage.ImportPelletKey) int {
		if a.ProjectID != b.ProjectID {
			if a.ProjectID < b.ProjectID {
				return -1
			}
			return 1
		}
		if a.Number < b.Number {
			return -1
		}
		if a.Number > b.Number {
			return 1
		}
		return 0
	})
	for _, key := range sortedKeys {
		pellet, found, loadErr := loadReferencedPellet(ctx, conn, key.ProjectID, key.Number)
		if loadErr != nil {
			return storage.ImportDestinationState{}, loadErr
		}
		if found {
			livePellets[key] = pellet
		}
	}

	return storage.ImportDestinationState{
		DatabaseID:          databaseID,
		ProjectID:           projectID,
		ProjectCode:         canonicalCode,
		Aliases:             aliases,
		NextPelletNumber:    nextNumber,
		ExistingPelletCount: existingPelletCount,
		ExistingActiveCount: existingActiveCount,
		ExistingMaxPriority: maxPriorityPtr,
		Groups:              groups,
		CodeToProject:       codeToProject,
		LivePellets:         livePellets,
	}, nil
}

func loadDestinationGroups(ctx context.Context, conn *sql.Conn, projectID int64) ([]storage.ImportDestinationGroup, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT group_id, name, context, revision
		FROM groups
		WHERE project_id = ?
		ORDER BY name COLLATE BINARY ASC`, projectID)
	if err != nil {
		return nil, importStorageError("read destination groups", err)
	}
	defer rows.Close()
	groups := make([]storage.ImportDestinationGroup, 0)
	for rows.Next() {
		var g storage.ImportDestinationGroup
		if err := rows.Scan(&g.ID, &g.Name, &g.Context, &g.Revision); err != nil {
			return nil, importStorageError("scan destination group", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, importStorageError("read destination groups", err)
	}
	return groups, nil
}

func lookupProjectCodeTarget(ctx context.Context, conn *sql.Conn, code string) (storage.ImportCodeTarget, bool, error) {
	var target storage.ImportCodeTarget
	err := conn.QueryRowContext(ctx, `
		SELECT p.project_id, p.code
		FROM projects AS p
		WHERE p.code = ?
		UNION ALL
		SELECT p.project_id, p.code
		FROM project_code_redirects AS r
		JOIN projects AS p ON p.project_id = r.project_id
		WHERE r.code = ?
		LIMIT 1`, code, code).Scan(&target.ProjectID, &target.ProjectCode)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ImportCodeTarget{}, false, nil
	}
	if err != nil {
		return storage.ImportCodeTarget{}, false, importStorageError("resolve project code", err)
	}
	return target, true, nil
}

func loadReferencedPellet(ctx context.Context, conn *sql.Conn, projectID, number int64) (storage.ImportReferencedPellet, bool, error) {
	var out storage.ImportReferencedPellet
	var kindText, statusText, updatedText string
	err := conn.QueryRowContext(ctx, `
		SELECT p.project_id, pr.code, p.number, p.kind, p.status, p.implementation_revision,
		       strftime('%Y-%m-%dT%H:%M:%fZ', p.updated_at)
		FROM pellets AS p
		JOIN projects AS pr ON pr.project_id = p.project_id
		WHERE p.project_id = ? AND p.number = ?`, projectID, number).Scan(
		&out.ProjectID, &out.ProjectCode, &out.Number, &kindText, &statusText,
		&out.ImplementationRevision, &updatedText,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return storage.ImportReferencedPellet{}, false, nil
	}
	if err != nil {
		return storage.ImportReferencedPellet{}, false, importStorageError("read referenced pellet", err)
	}
	out.Kind = domain.PelletKind(kindText)
	out.Status = domain.PelletStatus(statusText)
	parsedUpdated, parseErr := parseProjectTimestamp("referenced pellet updated_at", updatedText)
	if parseErr != nil {
		return storage.ImportReferencedPellet{}, false, importStorageError("parse referenced pellet updated_at", parseErr)
	}
	out.UpdatedAt = parsedUpdated
	return out, true, nil
}

func collectOmittedSpellings(snapshot storage.TransferSnapshot) []domain.PelletReference {
	included := make(map[int64]bool, len(snapshot.Pellets))
	for _, p := range snapshot.Pellets {
		included[p.SourceNumber] = true
	}
	scanCodes := make([]string, 0, 1+len(snapshot.Aliases))
	scanCodes = append(scanCodes, snapshot.Manifest.SourceCode)
	scanCodes = append(scanCodes, snapshot.Aliases...)

	seen := make(map[domain.PelletReference]bool)
	record := func(text string) {
		for _, m := range domain.ScanPelletReferences(text, scanCodes) {
			if !included[m.Reference.Number] {
				seen[m.Reference] = true
			}
		}
	}
	for _, g := range snapshot.Groups {
		record(g.Context)
	}
	for _, p := range snapshot.Pellets {
		record(p.Title)
		record(p.Description)
	}
	for _, t := range snapshot.Targets {
		record(t.Title)
		record(t.Description)
	}
	refs := make([]domain.PelletReference, 0, len(seen))
	for ref := range seen {
		refs = append(refs, ref)
	}
	return refs
}

// BuildImportPlan produces a deterministic, read-only ImportPlan from a
// validated TransferSnapshot, a consistent ImportDestinationState, and user
// resolution options. It never reads wall-clock time.
func BuildImportPlan(
	snapshot storage.TransferSnapshot,
	dest storage.ImportDestinationState,
	options storage.ImportOptions,
) (storage.ImportPlan, error) {
	return buildImportPlan(snapshot, dest, options, false)
}

func buildImportPlan(
	snapshot storage.TransferSnapshot,
	dest storage.ImportDestinationState,
	options storage.ImportOptions,
	allowMissingReviewTargets bool,
) (storage.ImportPlan, error) {
	if err := ValidateTransferSnapshot(snapshot); err != nil {
		return storage.ImportPlan{}, err
	}
	if snapshot.Digest == "" {
		return storage.ImportPlan{}, invalidTransferData("transfer snapshot digest is required")
	}
	if strings.TrimSpace(dest.DatabaseID) == "" {
		return storage.ImportPlan{}, importStorageError("verify destination database identity", errors.New("destination database_id is required"))
	}
	if options.LiteralRefs && len(options.LiteralMatchIDs) > 0 {
		return storage.ImportPlan{}, domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--literal-refs and --literal are mutually exclusive",
			map[string]any{"flags": []string{"--literal-refs", "--literal"}},
		)
	}
	if options.LiteralRefs && len(options.MapRefs) > 0 {
		return storage.ImportPlan{}, domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--literal-refs and --map-ref are mutually exclusive",
			map[string]any{"flags": []string{"--literal-refs", "--map-ref"}},
		)
	}

	sourceCode := snapshot.Manifest.SourceCode
	destCode := dest.ProjectCode

	// 1. Reject missing (purged) review targets until live storage supports a
	// validated insert path for missing snapshots.
	if !allowMissingReviewTargets {
		if err := rejectUnsupportedMissingReviewTargets(sourceCode, snapshot.Targets); err != nil {
			return storage.ImportPlan{}, err
		}
	}

	// 2. Validate --preserve-numbers eligibility without falling back.
	if options.PreserveNumbers {
		if err := validatePreserveNumbersEligibility(snapshot, dest); err != nil {
			return storage.ImportPlan{}, err
		}
	}

	// 3. Sort snapshot records deterministically and allocate destination IDs.
	pellets := append([]storage.TransferPellet(nil), snapshot.Pellets...)
	slices.SortFunc(pellets, func(a, b storage.TransferPellet) int {
		if a.SourceNumber < b.SourceNumber {
			return -1
		}
		if a.SourceNumber > b.SourceNumber {
			return 1
		}
		return 0
	})
	groups := append([]storage.TransferGroup(nil), snapshot.Groups...)
	slices.SortFunc(groups, func(a, b storage.TransferGroup) int {
		if a.GroupKey < b.GroupKey {
			return -1
		}
		if a.GroupKey > b.GroupKey {
			return 1
		}
		return 0
	})
	targets := append([]storage.TransferTarget(nil), snapshot.Targets...)
	slices.SortFunc(targets, func(a, b storage.TransferTarget) int {
		if a.CheckpointNumber != b.CheckpointNumber {
			if a.CheckpointNumber < b.CheckpointNumber {
				return -1
			}
			return 1
		}
		if a.Ordinal < b.Ordinal {
			return -1
		}
		if a.Ordinal > b.Ordinal {
			return 1
		}
		return 0
	})

	alloc, err := allocateImportNumbers(sourceCode, destCode, snapshot.Manifest, pellets, targets, dest.NextPelletNumber, options.PreserveNumbers)
	if err != nil {
		return storage.ImportPlan{}, err
	}

	// 4. Resolve all incoming groups together.
	groupPlan, groupConflicts, groupWarnings, resolvedRenames, resolvedUses, err := resolveImportGroups(groups, pellets, dest, options)
	if err != nil {
		return storage.ImportPlan{}, err
	}

	// 5. Validate explicit --map-ref rules against source aliases, included
	// pellets, conflicting alias rules, and destination live pellets.
	explicitMap, resolvedMapRefs, err := resolveExplicitMapRefs(snapshot, dest, options.MapRefs, alloc.sourceToDestPellet)
	if err != nil {
		return storage.ImportPlan{}, err
	}

	// 6. Scan all imported text fields, check --literal IDs, apply single-pass
	// simultaneous substitutions, check omitted refs, and validate field sizes.
	literalSet := make(map[string]bool, len(options.LiteralMatchIDs))
	uniqueLiterals := make([]string, 0, len(options.LiteralMatchIDs))
	for _, id := range options.LiteralMatchIDs {
		if id == "" {
			return storage.ImportPlan{}, domain.NewError(domain.Usage, "invalid_match_id", "literal match ID must not be empty", nil)
		}
		if !literalSet[id] {
			literalSet[id] = true
			uniqueLiterals = append(uniqueLiterals, id)
		}
	}
	slices.Sort(uniqueLiterals)
	matchedLiterals := make(map[string]bool, len(uniqueLiterals))

	scanCodes := make([]string, 0, 1+len(snapshot.Aliases))
	scanCodes = append(scanCodes, sourceCode)
	scanCodes = append(scanCodes, snapshot.Aliases...)

	var textMatches []storage.ImportTextMatch
	var textDiffs []storage.ImportTextDiff
	var conflicts []storage.ImportConflict
	var warnings []string

	conflicts = append(conflicts, groupConflicts...)
	warnings = append(warnings, groupWarnings...)

	explicitMapUsed := make(map[int64]int, len(explicitMap))
	omittedLookupKeys := make(map[domain.PelletReference]bool)

	type omittedAgg struct {
		sourceRef       string
		tokens          map[string]bool
		matchIDs        []string
		mappedTo        string
		replacedCount   int
		unchangedCount  int
		resolvesDestDB  bool
		destDBMatches   map[string]bool
		matchesNewAlloc bool
		newAllocIDs     map[string]bool
		acknowledged    bool
		blocking        bool
	}
	omittedByNum := make(map[int64]*omittedAgg)

	processText := func(ownerType, ownerKey, ownerLabel, destOwnerLabel, field, text string) string {
		scanned := domain.ScanPelletReferencesForImport(text, scanCodes)
		if len(scanned) == 0 {
			return text
		}
		replacements := make(map[int]string)
		for i, m := range scanned {
			matchID := domain.ComputeImportMatchID(snapshot.Digest, ownerKey, field, m.Start)
			if literalSet[matchID] {
				matchedLiterals[matchID] = true
			}
			sourceNum := m.Reference.Number
			sourceRef := domain.PelletReference{ProjectCode: sourceCode, Number: sourceNum}.String()
			destPelletNum, isIncluded := alloc.sourceToDestPellet[sourceNum]

			entry := storage.ImportTextMatch{
				MatchID:          matchID,
				OwnerType:        ownerType,
				Owner:            ownerLabel,
				DestinationOwner: destOwnerLabel,
				Field:            field,
				ByteOffset:       m.Start,
				ByteEnd:          m.End,
				Line:             m.Line,
				Column:           m.Column,
				Token:            m.Token,
				SourceReference:  sourceRef,
				ProtectionReason: m.Protection,
				Omitted:          !isIncluded,
				Snippet:          m.Snippet,
			}

			switch {
			case m.Protection != domain.TextProtectionNone:
				entry.Action = storage.ImportMatchSkipProtected
			case options.LiteralRefs || literalSet[matchID]:
				entry.Action = storage.ImportMatchSkipLiteral
			case isIncluded:
				rep := domain.PelletReference{ProjectCode: destCode, Number: destPelletNum}.String()
				entry.Action = storage.ImportMatchReplace
				entry.Replacement = rep
				entry.MappedBy = "selection"
				replacements[i] = rep
			default:
				if explicitDestNum, ok := explicitMap[sourceNum]; ok {
					rep := domain.PelletReference{ProjectCode: destCode, Number: explicitDestNum}.String()
					entry.Action = storage.ImportMatchReplace
					entry.Replacement = rep
					entry.MappedBy = "explicit_map"
					replacements[i] = rep
					explicitMapUsed[sourceNum]++
				} else {
					entry.Action = storage.ImportMatchKeepUnmapped
				}
			}

			if !isIncluded {
				agg := omittedByNum[sourceNum]
				if agg == nil {
					agg = &omittedAgg{
						sourceRef:     sourceRef,
						tokens:        make(map[string]bool),
						destDBMatches: make(map[string]bool),
						newAllocIDs:   make(map[string]bool),
					}
					if explicitDestNum, ok := explicitMap[sourceNum]; ok {
						agg.mappedTo = domain.PelletReference{ProjectCode: destCode, Number: explicitDestNum}.String()
					}
					omittedByNum[sourceNum] = agg
				}
				agg.tokens[m.Token] = true
				agg.matchIDs = append(agg.matchIDs, matchID)

				// Check if original spelling resolves in destination DB or matches a newly allocated ID.
				if codeTarget, known := dest.CodeToProject[m.Reference.ProjectCode]; known {
					if live, exists := dest.LivePellets[storage.ImportPelletKey{
						ProjectID: codeTarget.ProjectID,
						Number:    m.Reference.Number,
					}]; exists {
						liveID := domain.PelletReference{ProjectCode: live.ProjectCode, Number: live.Number}.String()
						entry.ResolvesInDestDB = true
						entry.DestDBMatch = liveID
						entry.DestDBProject = live.ProjectCode
						agg.resolvesDestDB = true
						agg.destDBMatches[liveID] = true
					}
					if codeTarget.ProjectID == dest.ProjectID {
						if allocSrcNum, willAlloc := alloc.destToSource[m.Reference.Number]; willAlloc {
							allocID := domain.PelletReference{ProjectCode: destCode, Number: m.Reference.Number}.String()
							allocSrcID := domain.PelletReference{ProjectCode: sourceCode, Number: allocSrcNum}.String()
							entry.MatchesNewAllocation = true
							entry.NewAllocationID = allocID
							entry.NewAllocationSourceID = allocSrcID
							agg.matchesNewAlloc = true
							agg.newAllocIDs[allocID] = true
						}
					}
				}

				if entry.Action == storage.ImportMatchReplace {
					agg.replacedCount++
				} else {
					omittedLookupKeys[m.Reference] = true
					agg.unchangedCount++
					if options.KeepUnmapped {
						entry.Acknowledged = true
						agg.acknowledged = true
					} else {
						agg.blocking = true
						conflicts = append(conflicts, buildUnmappedConflict(entry, destCode))
					}
				}
			}

			textMatches = append(textMatches, entry)
		}

		rewritten := domain.RewritePelletReferencesOnce(text, scanned, replacements)
		if rewritten != text {
			textDiffs = append(textDiffs, storage.ImportTextDiff{
				OwnerType:        ownerType,
				Owner:            ownerLabel,
				DestinationOwner: destOwnerLabel,
				Field:            field,
				ReplacementCount: len(replacements),
				Diff:             domain.UnifiedLineDiff(text, rewritten),
			})
		}
		return rewritten
	}

	// Scan imported group contexts (skip groups discarded via --use-group).
	groupResByKey := make(map[int64]*storage.ImportGroupResolution, len(groupPlan))
	for i := range groupPlan {
		res := &groupPlan[i]
		groupResByKey[res.GroupKey] = res
		if res.Action == storage.ImportGroupUseExisting {
			continue
		}
		srcGroup := groups[i]
		ownerKey := "group:" + srcGroup.Name
		rewritten := processText("group", ownerKey, srcGroup.Name, res.DestinationName, "context", srcGroup.Context)
		res.RewrittenContext = rewritten
		res.RewrittenContextBytes = len(rewritten)
		if err := storage.ValidateGroupContext(rewritten); err != nil {
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "field_size_exceeded",
				Message: fmt.Sprintf("group %q context exceeds maximum size after reference substitution (%d bytes > %d bytes)", srcGroup.Name, len(rewritten), storage.MaxGroupContextBytes),
				Group:   srcGroup.Name,
				Owner:   srcGroup.Name,
				Field:   "context",
				Hint:    "use --literal MATCH_ID or --literal-refs, or shorten the source group context before exporting",
			})
		}
	}

	// Scan pellets (title and description).
	plannedPellets := make([]storage.ImportPlannedPellet, len(pellets))
	pelletDestStatus := make(map[int64]domain.PelletStatus, len(pellets))
	for i, p := range pellets {
		srcID := domain.PelletReference{ProjectCode: sourceCode, Number: p.SourceNumber}.String()
		destNum := alloc.sourceToDestPellet[p.SourceNumber]
		destID := domain.PelletReference{ProjectCode: destCode, Number: destNum}.String()
		ownerKey := "pellet:" + srcID

		rewrittenTitle := processText("pellet", ownerKey, srcID, destID, "title", p.Title)
		rewrittenDesc := processText("pellet", ownerKey, srcID, destID, "description", p.Description)
		if !utf8.ValidString(rewrittenTitle) || strings.TrimSpace(rewrittenTitle) == "" {
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "invalid_substituted_field",
				Message: fmt.Sprintf("pellet %s title is invalid after reference substitution", srcID),
				Owner:   srcID,
				Field:   "title",
			})
		}
		if !utf8.ValidString(rewrittenDesc) {
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "invalid_substituted_field",
				Message: fmt.Sprintf("pellet %s description is invalid UTF-8 after reference substitution", srcID),
				Owner:   srcID,
				Field:   "description",
			})
		}

		destStatus := p.Status
		if destStatus == domain.PelletInProgress {
			destStatus = domain.PelletOpen
		}
		pelletDestStatus[p.SourceNumber] = destStatus

		plannedPellets[i] = storage.ImportPlannedPellet{
			Source:            p,
			DestinationNumber: destNum,
			DestinationStatus: destStatus,
			DestinationGroup:  p.GroupKey,
			RewrittenTitle:    rewrittenTitle,
			RewrittenDesc:     rewrittenDesc,
		}
	}

	// Scan checkpoint target snapshots (title and description) and remap scope.
	targetsByCP := make(map[int64][]storage.ImportCheckpointTargetPlan)
	for _, t := range targets {
		cpSrcID := domain.PelletReference{ProjectCode: sourceCode, Number: t.CheckpointNumber}.String()
		cpDestNum := alloc.sourceToDestPellet[t.CheckpointNumber]
		cpDestID := domain.PelletReference{ProjectCode: destCode, Number: cpDestNum}.String()

		tgtSrcID := domain.PelletReference{ProjectCode: sourceCode, Number: t.TargetNumber}.String()
		tgtDestNum := alloc.sourceToDestAll[t.TargetNumber]
		tgtDestID := domain.PelletReference{ProjectCode: destCode, Number: tgtDestNum}.String()

		ownerKey := fmt.Sprintf("checkpoint:%s:target:%d:%s", cpSrcID, t.Ordinal, tgtSrcID)
		ownerLabel := fmt.Sprintf("%s/%s", cpSrcID, tgtSrcID)
		destOwnerLabel := fmt.Sprintf("%s/%s", cpDestID, tgtDestID)

		rewrittenTitle := processText("checkpoint_target", ownerKey, ownerLabel, destOwnerLabel, "title", t.Title)
		rewrittenDesc := processText("checkpoint_target", ownerKey, ownerLabel, destOwnerLabel, "description", t.Description)
		if !utf8.ValidString(rewrittenTitle) || strings.TrimSpace(rewrittenTitle) == "" {
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "invalid_substituted_field",
				Message: fmt.Sprintf("checkpoint target %s title is invalid after reference substitution", ownerLabel),
				Owner:   ownerLabel,
				Field:   "title",
			})
		}
		if !utf8.ValidString(rewrittenDesc) {
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "invalid_substituted_field",
				Message: fmt.Sprintf("checkpoint target %s description is invalid UTF-8 after reference substitution", ownerLabel),
				Owner:   ownerLabel,
				Field:   "description",
			})
		}

		var statusPtr *domain.PelletStatus
		var reason string
		if t.TargetMissing {
			reason = "target_missing"
		} else {
			st := pelletDestStatus[t.TargetNumber]
			statusPtr = &st
			if st == domain.PelletClosed {
				reason = "ready"
			} else {
				reason = "target_incomplete"
			}
		}

		targetsByCP[t.CheckpointNumber] = append(targetsByCP[t.CheckpointNumber], storage.ImportCheckpointTargetPlan{
			Ordinal:                      t.Ordinal,
			SourceTargetNumber:           t.TargetNumber,
			SourceTargetID:               tgtSrcID,
			DestinationTargetNumber:      tgtDestNum,
			DestinationTargetID:          tgtDestID,
			DestinationSelectedReference: tgtDestID,
			TargetStatus:                 statusPtr,
			Missing:                      t.TargetMissing,
			Reason:                       reason,
			RewrittenTitle:               rewrittenTitle,
			RewrittenDescription:         rewrittenDesc,
		})
	}

	// Reject any unknown --literal MATCH_ID.
	for _, id := range uniqueLiterals {
		if !matchedLiterals[id] {
			return storage.ImportPlan{}, domain.NewError(
				domain.NotFound,
				"unknown_match_id",
				fmt.Sprintf("literal match ID %q was not found in this transfer file", id),
				map[string]any{"match_id": id},
			)
		}
	}

	// Warn if any --map-ref matched zero rewritable occurrences.
	for _, rule := range resolvedMapRefs {
		if explicitMapUsed[rule.SourceNumber] == 0 {
			warnings = append(warnings, fmt.Sprintf(
				"--map-ref %s %s did not rewrite any unprotected non-literal text occurrence",
				rule.SourceID, rule.DestinationID,
			))
		}
	}

	// Build sorted omitted references summary and omitted warnings.
	omittedNums := make([]int64, 0, len(omittedByNum))
	for num := range omittedByNum {
		omittedNums = append(omittedNums, num)
	}
	slices.Sort(omittedNums)
	omittedRefs := make([]storage.ImportOmittedReference, len(omittedNums))
	for i, num := range omittedNums {
		agg := omittedByNum[num]
		tokens := sortedMapKeys(agg.tokens)
		destDBMatches := sortedMapKeys(agg.destDBMatches)
		newAllocIDs := sortedMapKeys(agg.newAllocIDs)
		omittedRefs[i] = storage.ImportOmittedReference{
			SourceReference:      agg.sourceRef,
			Tokens:               tokens,
			MatchIDs:             agg.matchIDs,
			MappedTo:             agg.mappedTo,
			ReplacedCount:        agg.replacedCount,
			UnchangedCount:       agg.unchangedCount,
			ResolvesInDestDB:     agg.resolvesDestDB,
			DestDBMatches:        destDBMatches,
			MatchesNewAllocation: agg.matchesNewAlloc,
			NewAllocationIDs:     newAllocIDs,
			Acknowledged:         agg.acknowledged,
			Blocking:             agg.blocking,
		}
		if agg.unchangedCount > 0 {
			msg := fmt.Sprintf("omitted source reference %s remains unchanged (%d occurrence(s))", agg.sourceRef, agg.unchangedCount)
			var notes []string
			if agg.resolvesDestDB {
				notes = append(notes, fmt.Sprintf("resolves in destination database to %s", strings.Join(destDBMatches, ", ")))
			}
			if agg.matchesNewAlloc {
				notes = append(notes, fmt.Sprintf("matches newly allocated ID %s", strings.Join(newAllocIDs, ", ")))
			}
			if len(notes) > 0 {
				msg += ": " + strings.Join(notes, "; ")
			}
			if agg.acknowledged {
				msg += " (acknowledged via --keep-unmapped)"
			}
			warnings = append(warnings, msg)
		}
	}

	// Build ID map, lifecycle changes, review checkpoint plans, queue plan, and counts.
	idMap := make([]storage.ImportPelletMapping, len(plannedPellets))
	lifecycleChanges := make([]storage.ImportLifecycleChange, 0)
	checkpoints := make([]storage.ImportCheckpointPlan, 0)
	checkpointReady := make(map[int64]bool)

	var counts storage.ImportCounts
	counts.Pellets = len(plannedPellets)
	counts.Groups = len(groupPlan)
	counts.Targets = len(targets)
	for _, g := range groupPlan {
		switch g.Action {
		case storage.ImportGroupCreate, storage.ImportGroupRename:
			counts.GroupsCreated++
		case storage.ImportGroupUseExisting:
			counts.GroupsReused++
		case storage.ImportGroupConflict:
			counts.GroupsConflicting++
		}
	}

	var activeQueueItems []storage.ImportQueueItem
	var closedCount, maybeLaterCount, removedReviewCount int

	for i, pp := range plannedPellets {
		p := pp.Source
		srcID := domain.PelletReference{ProjectCode: sourceCode, Number: p.SourceNumber}.String()
		destID := domain.PelletReference{ProjectCode: destCode, Number: pp.DestinationNumber}.String()

		var groupNamePtr *string
		if p.GroupKey != nil {
			if gr := groupResByKey[*p.GroupKey]; gr != nil {
				name := gr.DestinationName
				groupNamePtr = &name
			}
		}

		idMap[i] = storage.ImportPelletMapping{
			SourceNumber:      p.SourceNumber,
			SourceID:          srcID,
			DestinationNumber: pp.DestinationNumber,
			DestinationID:     destID,
			Kind:              p.Kind,
			SourceStatus:      p.Status,
			DestinationStatus: pp.DestinationStatus,
			GroupName:         groupNamePtr,
			ActiveRank:        p.ActiveRank,
			ReviewRemoved:     p.ReviewRemoved,
		}

		incrementStatusCounts(&counts.BySourceStatus, p.Status)
		incrementStatusCounts(&counts.ByDestinationStatus, pp.DestinationStatus)
		switch p.Kind {
		case domain.PelletOrdinary:
			counts.ByKind.Ordinary++
		case domain.PelletReviewCheckpoint:
			counts.ByKind.ReviewCheckpoint++
			cpTargets := targetsByCP[p.SourceNumber]
			ready := len(cpTargets) > 0
			for _, t := range cpTargets {
				if t.Reason != "ready" && t.Reason != "target_missing" {
					ready = false
					break
				}
			}
			checkpointReady[p.SourceNumber] = ready
			checkpoints = append(checkpoints, storage.ImportCheckpointPlan{
				SourceNumber:      p.SourceNumber,
				SourceID:          srcID,
				DestinationNumber: pp.DestinationNumber,
				DestinationID:     destID,
				DestinationStatus: pp.DestinationStatus,
				Removed:           p.ReviewRemoved,
				Ready:             ready,
				Targets:           cpTargets,
			})
		}

		if p.Status == domain.PelletInProgress {
			lifecycleChanges = append(lifecycleChanges, storage.ImportLifecycleChange{
				SourceID:         srcID,
				DestinationID:    destID,
				FromStatus:       domain.PelletInProgress,
				ToStatus:         domain.PelletOpen,
				OwnershipCleared: true,
				Reason:           "in_progress pellets are imported as open without workspace ownership",
			})
		}

		switch pp.DestinationStatus {
		case domain.PelletOpen:
			item := storage.ImportQueueItem{
				SourceID:          srcID,
				DestinationID:     destID,
				ActiveRank:        *p.ActiveRank,
				Kind:              p.Kind,
				SourceStatus:      p.Status,
				DestinationStatus: pp.DestinationStatus,
			}
			if p.Kind == domain.PelletReviewCheckpoint {
				r := checkpointReady[p.SourceNumber]
				item.Ready = &r
			}
			activeQueueItems = append(activeQueueItems, item)
		case domain.PelletClosed:
			closedCount++
		case domain.PelletMaybeLater:
			maybeLaterCount++
			if p.ReviewRemoved {
				removedReviewCount++
			}
		}
	}

	slices.SortFunc(activeQueueItems, func(a, b storage.ImportQueueItem) int {
		if a.ActiveRank < b.ActiveRank {
			return -1
		}
		if a.ActiveRank > b.ActiveRank {
			return 1
		}
		return strings.Compare(a.SourceID, b.SourceID)
	})

	rebalanceRequired := false
	if len(activeQueueItems) > 0 && dest.ExistingMaxPriority != nil {
		needed := int64(len(activeQueueItems)) * domain.PelletPriorityStride
		if *dest.ExistingMaxPriority > math.MaxInt64-needed {
			rebalanceRequired = true
		}
	}

	// Text match counts & protected-text review warning.
	counts.TextMatches = len(textMatches)
	counts.TextModifiedFields = len(textDiffs)
	counts.OmittedReferenceCount = len(omittedRefs)
	for _, m := range textMatches {
		switch m.Action {
		case storage.ImportMatchReplace:
			counts.TextReplacements++
		case storage.ImportMatchSkipProtected:
			counts.TextSkippedProtected++
		case storage.ImportMatchSkipLiteral:
			counts.TextSkippedLiteral++
		case storage.ImportMatchKeepUnmapped:
			counts.TextUnmappedOmitted++
		}
	}
	if counts.TextSkippedProtected > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"%d source reference match(es) in URLs, Markdown link destinations, or file paths were skipped; review manually",
			counts.TextSkippedProtected,
		))
	}
	if options.LiteralRefs && counts.TextSkippedLiteral > 0 {
		warnings = append(warnings, fmt.Sprintf(
			"--literal-refs disabled all free-text reference substitutions (%d match(es) left unchanged); structured membership and review links still use the ID map",
			counts.TextSkippedLiteral,
		))
	}

	resolvedOptions := storage.ImportResolvedOptions{
		PreserveNumbers: options.PreserveNumbers,
		CopyAgain:       options.CopyAgain,
		LiteralRefs:     options.LiteralRefs,
		KeepUnmapped:    options.KeepUnmapped,
		RenameGroups:    resolvedRenames,
		UseGroups:       resolvedUses,
		MapRefs:         resolvedMapRefs,
		LiteralMatchIDs: uniqueLiterals,
	}

	applicable := len(conflicts) == 0
	plan := storage.ImportPlan{
		Applicable:             applicable,
		FileDigest:             snapshot.Digest,
		ExportUUID:             snapshot.Manifest.ExportUUID,
		FormatVersion:          snapshot.Manifest.FormatVersion,
		SourceProject:          sourceCode,
		SourceAliases:          append([]string(nil), snapshot.Aliases...),
		SelectionMode:          snapshot.Manifest.SelectionMode,
		DestinationDatabaseID:  dest.DatabaseID,
		DestinationProject:     destCode,
		DestinationProjectID:   dest.ProjectID,
		DestinationAliases:     append([]string(nil), dest.Aliases...),
		NextPelletNumberBefore: dest.NextPelletNumber,
		NextPelletNumberAfter:  alloc.nextNumberAfter,
		Options:                resolvedOptions,
		Counts:                 counts,
		IDMap:                  idMap,
		Reservations:           alloc.reservations,
		Groups:                 groupPlan,
		Queue: storage.ImportQueuePlan{
			ExistingActiveCount: dest.ExistingActiveCount,
			AppendedActiveCount: len(activeQueueItems),
			RebalanceRequired:   rebalanceRequired,
			ClosedCount:         closedCount,
			MaybeLaterCount:     maybeLaterCount,
			RemovedReviewCount:  removedReviewCount,
			AppendedOrder:       activeQueueItems,
		},
		LifecycleChanges:  lifecycleChanges,
		ReviewCheckpoints: checkpoints,
		TextDiffs:         textDiffs,
		TextMatches:       textMatches,
		OmittedReferences: omittedRefs,
		Warnings:          warnings,
		Conflicts:         conflicts,
		PlannedPellets:    plannedPellets,
	}

	if applicable {
		token, tokenErr := computeImportPlanToken(plan, dest, omittedLookupKeys)
		if tokenErr != nil {
			return storage.ImportPlan{}, tokenErr
		}
		plan.PlanToken = token
	}

	return plan, nil
}

func rejectUnsupportedMissingReviewTargets(sourceCode string, targets []storage.TransferTarget) error {
	cpSet := make(map[int64]bool)
	tgtSet := make(map[int64]bool)
	for _, t := range targets {
		if t.TargetMissing {
			cpSet[t.CheckpointNumber] = true
			tgtSet[t.TargetNumber] = true
		}
	}
	if len(cpSet) == 0 {
		return nil
	}
	cpNums := make([]int64, 0, len(cpSet))
	for n := range cpSet {
		cpNums = append(cpNums, n)
	}
	slices.Sort(cpNums)
	cpIDs := make([]string, len(cpNums))
	for i, n := range cpNums {
		cpIDs[i] = domain.PelletReference{ProjectCode: sourceCode, Number: n}.String()
	}

	tgtNums := make([]int64, 0, len(tgtSet))
	for n := range tgtSet {
		tgtNums = append(tgtNums, n)
	}
	slices.Sort(tgtNums)
	tgtIDs := make([]string, len(tgtNums))
	for i, n := range tgtNums {
		tgtIDs[i] = domain.PelletReference{ProjectCode: sourceCode, Number: n}.String()
	}

	return domain.NewError(
		domain.Conflict,
		"missing_review_targets_unsupported",
		fmt.Sprintf(
			"cannot import review checkpoint(s) %s with purged missing target(s) (%s) until missing-target snapshot storage is supported",
			strings.Join(cpIDs, ", "),
			strings.Join(tgtIDs, ", "),
		),
		map[string]any{
			"checkpoints":     cpIDs,
			"missing_targets": tgtIDs,
		},
	)
}

func validatePreserveNumbersEligibility(snapshot storage.TransferSnapshot, dest storage.ImportDestinationState) error {
	var reasons []string
	if snapshot.Manifest.SelectionMode != storage.TransferSelectionAll || snapshot.Manifest.NextPelletNumber == nil {
		reasons = append(reasons, "transfer file must be a whole-project (--all) export")
	}
	if dest.NextPelletNumber != 1 || dest.ExistingPelletCount != 0 {
		reasons = append(reasons, fmt.Sprintf("destination project %q has already allocated pellets (next_pellet_number=%d)", dest.ProjectCode, dest.NextPelletNumber))
	}
	if len(dest.Groups) != 0 {
		reasons = append(reasons, fmt.Sprintf("destination project %q already has %d group(s)", dest.ProjectCode, len(dest.Groups)))
	}
	if len(reasons) == 0 {
		return nil
	}
	return domain.NewError(
		domain.Conflict,
		"preserve_numbers_ineligible",
		fmt.Sprintf("--preserve-numbers is not eligible: %s", strings.Join(reasons, "; ")),
		map[string]any{
			"destination_project":   dest.ProjectCode,
			"selection_mode":        snapshot.Manifest.SelectionMode,
			"next_pellet_number":    dest.NextPelletNumber,
			"existing_pellet_count": dest.ExistingPelletCount,
			"existing_group_count":  len(dest.Groups),
			"reasons":               reasons,
		},
	)
}

type importAllocation struct {
	sourceToDestPellet map[int64]int64
	sourceToDestAll    map[int64]int64
	destToSource       map[int64]int64
	reservations       []storage.ImportReservation
	nextNumberAfter    int64
}

func allocateImportNumbers(
	sourceCode string,
	destCode string,
	manifest storage.TransferManifest,
	pellets []storage.TransferPellet,
	targets []storage.TransferTarget,
	destNextNumber int64,
	preserveNumbers bool,
) (importAllocation, error) {
	sourceToDestPellet := make(map[int64]int64, len(pellets))
	sourceToDestAll := make(map[int64]int64, len(pellets))
	destToSource := make(map[int64]int64, len(pellets))

	missingSet := make(map[int64]bool)
	for _, t := range targets {
		if t.TargetMissing {
			missingSet[t.TargetNumber] = true
		}
	}

	type allocItem struct {
		sourceNum int64
		missing   bool
	}
	items := make([]allocItem, 0, len(pellets)+len(missingSet))
	for _, p := range pellets {
		items = append(items, allocItem{sourceNum: p.SourceNumber, missing: false})
	}
	for num := range missingSet {
		items = append(items, allocItem{sourceNum: num, missing: true})
	}
	slices.SortFunc(items, func(a, b allocItem) int {
		if a.sourceNum < b.sourceNum {
			return -1
		}
		if a.sourceNum > b.sourceNum {
			return 1
		}
		return 0
	})

	if !preserveNumbers {
		if destNextNumber <= 0 {
			return importAllocation{}, domain.NewError(
				domain.Storage,
				"invalid_destination_state",
				fmt.Sprintf("destination project %q has invalid next_pellet_number=%d", destCode, destNextNumber),
				map[string]any{
					"destination_project": destCode,
					"next_pellet_number":  destNextNumber,
				},
			)
		}
		requested := int64(len(items))
		available := math.MaxInt64 - destNextNumber
		if requested > available {
			return importAllocation{}, domain.NewError(
				domain.Conflict,
				"pellet_number_exhausted",
				fmt.Sprintf("destination project %q cannot allocate %d pellet number(s) from next_pellet_number=%d without overflowing int64", destCode, requested, destNextNumber),
				map[string]any{
					"destination_project": destCode,
					"next_pellet_number":  destNextNumber,
					"requested_count":     requested,
					"available_capacity":  available,
				},
			)
		}
	}

	reservations := make([]storage.ImportReservation, 0, len(missingSet))
	nextNum := destNextNumber
	for _, item := range items {
		var destNum int64
		if preserveNumbers {
			destNum = item.sourceNum
		} else {
			destNum = nextNum
			nextNum++
		}
		sourceToDestAll[item.sourceNum] = destNum
		destToSource[destNum] = item.sourceNum
		if item.missing {
			reservations = append(reservations, storage.ImportReservation{
				SourceNumber:      item.sourceNum,
				SourceID:          domain.PelletReference{ProjectCode: sourceCode, Number: item.sourceNum}.String(),
				DestinationNumber: destNum,
				DestinationID:     domain.PelletReference{ProjectCode: destCode, Number: destNum}.String(),
			})
		} else {
			sourceToDestPellet[item.sourceNum] = destNum
		}
	}

	nextAfter := nextNum
	if preserveNumbers && manifest.NextPelletNumber != nil {
		nextAfter = *manifest.NextPelletNumber
	}

	return importAllocation{
		sourceToDestPellet: sourceToDestPellet,
		sourceToDestAll:    sourceToDestAll,
		destToSource:       destToSource,
		reservations:       reservations,
		nextNumberAfter:    nextAfter,
	}, nil
}

func resolveImportGroups(
	groups []storage.TransferGroup,
	pellets []storage.TransferPellet,
	dest storage.ImportDestinationState,
	options storage.ImportOptions,
) (
	[]storage.ImportGroupResolution,
	[]storage.ImportConflict,
	[]string,
	[]storage.ImportGroupRule,
	[]storage.ImportGroupRule,
	error,
) {
	sourceByName := make(map[string]storage.TransferGroup, len(groups))
	for _, g := range groups {
		sourceByName[g.Name] = g
	}
	destByName := make(map[string]storage.ImportDestinationGroup, len(dest.Groups))
	for _, g := range dest.Groups {
		destByName[g.Name] = g
	}
	memberCountByKey := make(map[int64]int, len(groups))
	for _, p := range pellets {
		if p.GroupKey != nil {
			memberCountByKey[*p.GroupKey]++
		}
	}

	renameBySource := make(map[string]string, len(options.RenameGroups))
	useBySource := make(map[string]string, len(options.UseGroups))

	for _, rule := range options.RenameGroups {
		if err := storage.ValidateGroupName(rule.Source); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if err := storage.ValidateGroupName(rule.Target); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if _, ok := sourceByName[rule.Source]; !ok {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.NotFound,
				"group_not_found",
				fmt.Sprintf("incoming group %q was not found in the transfer file", rule.Source),
				map[string]any{"group": rule.Source},
			)
		}
		if _, dup := renameBySource[rule.Source]; dup {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.Usage,
				"conflicting_group_rule",
				fmt.Sprintf("incoming group %q has multiple --rename-group rules", rule.Source),
				map[string]any{"group": rule.Source},
			)
		}
		if _, exists := destByName[rule.Target]; exists {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.Conflict,
				"group_conflict",
				fmt.Sprintf("--rename-group target %q already exists in destination project %q", rule.Target, dest.ProjectCode),
				map[string]any{"source_group": rule.Source, "target_group": rule.Target, "destination_project": dest.ProjectCode},
			)
		}
		renameBySource[rule.Source] = rule.Target
	}

	for _, rule := range options.UseGroups {
		if err := storage.ValidateGroupName(rule.Source); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if err := storage.ValidateGroupName(rule.Target); err != nil {
			return nil, nil, nil, nil, nil, err
		}
		if _, ok := sourceByName[rule.Source]; !ok {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.NotFound,
				"group_not_found",
				fmt.Sprintf("incoming group %q was not found in the transfer file", rule.Source),
				map[string]any{"group": rule.Source},
			)
		}
		if _, conflict := renameBySource[rule.Source]; conflict {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.Usage,
				"conflicting_group_rule",
				fmt.Sprintf("incoming group %q cannot specify both --rename-group and --use-group", rule.Source),
				map[string]any{"group": rule.Source},
			)
		}
		if _, dup := useBySource[rule.Source]; dup {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.Usage,
				"conflicting_group_rule",
				fmt.Sprintf("incoming group %q has multiple --use-group rules", rule.Source),
				map[string]any{"group": rule.Source},
			)
		}
		if _, exists := destByName[rule.Target]; !exists {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.NotFound,
				"group_not_found",
				fmt.Sprintf("destination group %q was not found in project %q", rule.Target, dest.ProjectCode),
				map[string]any{"group": rule.Target, "project": dest.ProjectCode},
			)
		}
		useBySource[rule.Source] = rule.Target
	}

	// Resolve all created/renamed/default names together to detect duplicate new names.
	newNameOwners := make(map[string]string, len(groups))
	for _, g := range groups {
		if _, isUse := useBySource[g.Name]; isUse {
			continue
		}
		targetName := g.Name
		if renamed, isRename := renameBySource[g.Name]; isRename {
			targetName = renamed
		}
		if prevOwner, dup := newNameOwners[targetName]; dup {
			return nil, nil, nil, nil, nil, domain.NewError(
				domain.Conflict,
				"duplicate_group_name",
				fmt.Sprintf("incoming groups %q and %q both resolve to new group name %q", prevOwner, g.Name, targetName),
				map[string]any{"target_group": targetName, "source_groups": []string{prevOwner, g.Name}},
			)
		}
		newNameOwners[targetName] = g.Name
	}

	resolutions := make([]storage.ImportGroupResolution, len(groups))
	var conflicts []storage.ImportConflict
	var warnings []string

	for i, g := range groups {
		res := storage.ImportGroupResolution{
			GroupKey:             g.GroupKey,
			SourceName:           g.Name,
			MemberCount:          memberCountByKey[g.GroupKey],
			IncomingContextBytes: len(g.Context),
		}

		if existingName, isUse := useBySource[g.Name]; isUse {
			existing := destByName[existingName]
			existingID := existing.ID
			existingRev := existing.Revision
			existingBytes := len(existing.Context)

			res.Action = storage.ImportGroupUseExisting
			res.DestinationName = existing.Name
			res.ExistingGroupID = &existingID
			res.ExistingRevision = &existingRev
			res.ExistingContextBytes = &existingBytes
			if existing.Context != g.Context {
				res.ContextDiff = domain.UnifiedLineDiff(existing.Context, g.Context)
			}
			if g.Context != "" {
				res.DiscardedIncomingContext = true
				res.DiscardedContextBytes = len(g.Context)
				if existing.Context == g.Context {
					warnings = append(warnings, fmt.Sprintf(
						"group %q -> existing %q (revision %d): discarding %d bytes of identical incoming context",
						g.Name, existing.Name, existing.Revision, len(g.Context),
					))
				} else {
					warnings = append(warnings, fmt.Sprintf(
						"group %q -> existing %q (revision %d): discarding %d bytes of differing incoming context; keeping existing context (%d bytes)",
						g.Name, existing.Name, existing.Revision, len(g.Context), len(existing.Context),
					))
				}
			}
		} else if newName, isRename := renameBySource[g.Name]; isRename {
			res.Action = storage.ImportGroupRename
			res.DestinationName = newName
		} else if existing, collides := destByName[g.Name]; collides {
			existingID := existing.ID
			existingRev := existing.Revision
			existingBytes := len(existing.Context)

			res.Action = storage.ImportGroupConflict
			res.DestinationName = g.Name
			res.ExistingGroupID = &existingID
			res.ExistingRevision = &existingRev
			res.ExistingContextBytes = &existingBytes
			if existing.Context != g.Context {
				res.ContextDiff = domain.UnifiedLineDiff(existing.Context, g.Context)
			}
			conflicts = append(conflicts, storage.ImportConflict{
				Kind:    "group_conflict",
				Message: fmt.Sprintf("destination project %q already has a group named %q (revision %d)", dest.ProjectCode, g.Name, existing.Revision),
				Group:   g.Name,
				Hint:    fmt.Sprintf("re-run with --rename-group %q NEW_NAME or --use-group %q %q", g.Name, g.Name, g.Name),
			})
		} else {
			res.Action = storage.ImportGroupCreate
			res.DestinationName = g.Name
		}

		resolutions[i] = res
	}

	resolvedRenames := make([]storage.ImportGroupRule, 0, len(renameBySource))
	for src, dst := range renameBySource {
		resolvedRenames = append(resolvedRenames, storage.ImportGroupRule{Source: src, Target: dst})
	}
	slices.SortFunc(resolvedRenames, func(a, b storage.ImportGroupRule) int {
		return strings.Compare(a.Source, b.Source)
	})
	resolvedUses := make([]storage.ImportGroupRule, 0, len(useBySource))
	for src, dst := range useBySource {
		resolvedUses = append(resolvedUses, storage.ImportGroupRule{Source: src, Target: dst})
	}
	slices.SortFunc(resolvedUses, func(a, b storage.ImportGroupRule) int {
		return strings.Compare(a.Source, b.Source)
	})

	return resolutions, conflicts, warnings, resolvedRenames, resolvedUses, nil
}

func resolveExplicitMapRefs(
	snapshot storage.TransferSnapshot,
	dest storage.ImportDestinationState,
	rules []storage.ImportRefRule,
	included map[int64]int64,
) (map[int64]int64, []storage.ImportResolvedMapRef, error) {
	sourceCodes := make(map[string]bool, 1+len(snapshot.Aliases))
	sourceCodes[snapshot.Manifest.SourceCode] = true
	for _, a := range snapshot.Aliases {
		sourceCodes[a] = true
	}

	explicitMap := make(map[int64]int64, len(rules))
	for _, rule := range rules {
		if !sourceCodes[rule.Old.ProjectCode] {
			return nil, nil, domain.NewError(
				domain.Usage,
				"reference_project_mismatch",
				fmt.Sprintf("--map-ref source reference %s does not belong to source project %q", rule.Old.String(), snapshot.Manifest.SourceCode),
				map[string]any{
					"reference":      rule.Old.String(),
					"source_project": snapshot.Manifest.SourceCode,
				},
			)
		}
		if _, isIncluded := included[rule.Old.Number]; isIncluded {
			return nil, nil, domain.NewError(
				domain.Conflict,
				"map_ref_included_pellet",
				fmt.Sprintf("--map-ref cannot override included source pellet %s", domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: rule.Old.Number}.String()),
				map[string]any{
					"reference":        rule.Old.String(),
					"source_reference": domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: rule.Old.Number}.String(),
				},
			)
		}

		destTarget, ok := dest.CodeToProject[rule.Existing.ProjectCode]
		if !ok || destTarget.ProjectID != dest.ProjectID {
			return nil, nil, domain.NewError(
				domain.Usage,
				"reference_project_mismatch",
				fmt.Sprintf("--map-ref destination target %s does not belong to destination project %q", rule.Existing.String(), dest.ProjectCode),
				map[string]any{
					"reference":           rule.Existing.String(),
					"destination_project": dest.ProjectCode,
				},
			)
		}
		if _, exists := dest.LivePellets[storage.ImportPelletKey{
			ProjectID: dest.ProjectID,
			Number:    rule.Existing.Number,
		}]; !exists {
			return nil, nil, pelletNotFound(domain.PelletReference{ProjectCode: dest.ProjectCode, Number: rule.Existing.Number})
		}

		if prevDestNum, dup := explicitMap[rule.Old.Number]; dup && prevDestNum != rule.Existing.Number {
			return nil, nil, domain.NewError(
				domain.Usage,
				"conflicting_map_ref",
				fmt.Sprintf("conflicting --map-ref rules for source pellet %s (maps to both %s and %s)",
					domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: rule.Old.Number}.String(),
					domain.PelletReference{ProjectCode: dest.ProjectCode, Number: prevDestNum}.String(),
					domain.PelletReference{ProjectCode: dest.ProjectCode, Number: rule.Existing.Number}.String(),
				),
				map[string]any{
					"source_reference": domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: rule.Old.Number}.String(),
				},
			)
		}
		explicitMap[rule.Old.Number] = rule.Existing.Number
	}

	nums := make([]int64, 0, len(explicitMap))
	for num := range explicitMap {
		nums = append(nums, num)
	}
	slices.Sort(nums)
	resolved := make([]storage.ImportResolvedMapRef, len(nums))
	for i, srcNum := range nums {
		dstNum := explicitMap[srcNum]
		resolved[i] = storage.ImportResolvedMapRef{
			SourceNumber:      srcNum,
			SourceID:          domain.PelletReference{ProjectCode: snapshot.Manifest.SourceCode, Number: srcNum}.String(),
			DestinationNumber: dstNum,
			DestinationID:     domain.PelletReference{ProjectCode: dest.ProjectCode, Number: dstNum}.String(),
		}
	}
	return explicitMap, resolved, nil
}

func buildUnmappedConflict(m storage.ImportTextMatch, destCode string) storage.ImportConflict {
	var parts []string
	parts = append(parts, fmt.Sprintf("omitted source reference %s (token %q in %s.%s at %d:%d)", m.SourceReference, m.Token, m.Owner, m.Field, m.Line, m.Column))
	if m.ResolvesInDestDB {
		parts = append(parts, fmt.Sprintf("resolves in destination database to %s", m.DestDBMatch))
	}
	if m.MatchesNewAllocation {
		parts = append(parts, fmt.Sprintf("will match newly allocated %s (from %s)", m.NewAllocationID, m.NewAllocationSourceID))
	}
	hint := fmt.Sprintf("re-export with --pellet %s, map with --map-ref %s %s-N, or accept unchanged with --keep-unmapped", m.SourceReference, m.SourceReference, destCode)
	if m.Action == storage.ImportMatchSkipProtected || m.Action == storage.ImportMatchSkipLiteral {
		parts = append(parts, fmt.Sprintf("skipped (%s)", m.Action))
		hint = fmt.Sprintf("protected/literal match cannot be rewritten by --map-ref; re-export with --pellet %s or acknowledge with --keep-unmapped", m.SourceReference)
	}
	return storage.ImportConflict{
		Kind:            "unmapped_source_reference",
		Message:         strings.Join(parts, "; "),
		SourceReference: m.SourceReference,
		MatchID:         m.MatchID,
		Owner:           m.Owner,
		Field:           m.Field,
		Hint:            hint,
	}
}

func incrementStatusCounts(counts *storage.ExportStatusCounts, status domain.PelletStatus) {
	switch status {
	case domain.PelletOpen:
		counts.Open++
	case domain.PelletInProgress:
		counts.InProgress++
	case domain.PelletClosed:
		counts.Closed++
	case domain.PelletMaybeLater:
		counts.MaybeLater++
	}
}

func sortedMapKeys(m map[string]bool) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sha256HexString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func computeImportPlanToken(
	plan storage.ImportPlan,
	dest storage.ImportDestinationState,
	omittedLookupKeys map[domain.PelletReference]bool,
) (string, error) {
	type tokenGroup struct {
		GroupKey             int64                     `json:"group_key"`
		SourceName           string                    `json:"source_name"`
		Action               storage.ImportGroupAction `json:"action"`
		DestinationName      string                    `json:"destination_name"`
		RewrittenContextHash string                    `json:"rewritten_context_sha256,omitempty"`
		ExistingGroupID      *int64                    `json:"existing_group_id,omitempty"`
		ExistingRevision     *int64                    `json:"existing_revision,omitempty"`
		ExistingContextHash  string                    `json:"existing_context_sha256,omitempty"`
	}
	destGroupByName := make(map[string]storage.ImportDestinationGroup, len(dest.Groups))
	for _, dg := range dest.Groups {
		destGroupByName[dg.Name] = dg
	}
	tGroups := make([]tokenGroup, len(plan.Groups))
	for i, g := range plan.Groups {
		tg := tokenGroup{
			GroupKey:        g.GroupKey,
			SourceName:      g.SourceName,
			Action:          g.Action,
			DestinationName: g.DestinationName,
		}
		if g.Action == storage.ImportGroupUseExisting {
			tg.ExistingGroupID = g.ExistingGroupID
			tg.ExistingRevision = g.ExistingRevision
			if dg, ok := destGroupByName[g.DestinationName]; ok {
				tg.ExistingContextHash = sha256HexString(dg.Context)
			}
		} else {
			tg.RewrittenContextHash = sha256HexString(g.RewrittenContext)
		}
		tGroups[i] = tg
	}

	type tokenPellet struct {
		SourceNumber      int64               `json:"source_number"`
		DestinationNumber int64               `json:"destination_number"`
		Kind              domain.PelletKind   `json:"kind"`
		DestinationStatus domain.PelletStatus `json:"destination_status"`
		GroupKey          *int64              `json:"group_key,omitempty"`
		ActiveRank        *int64              `json:"active_rank,omitempty"`
		ReviewRemoved     bool                `json:"review_removed"`
		TitleHash         string              `json:"title_sha256"`
		DescriptionHash   string              `json:"description_sha256"`
	}
	tPellets := make([]tokenPellet, len(plan.PlannedPellets))
	for i, pp := range plan.PlannedPellets {
		tPellets[i] = tokenPellet{
			SourceNumber:      pp.Source.SourceNumber,
			DestinationNumber: pp.DestinationNumber,
			Kind:              pp.Source.Kind,
			DestinationStatus: pp.DestinationStatus,
			GroupKey:          pp.DestinationGroup,
			ActiveRank:        pp.Source.ActiveRank,
			ReviewRemoved:     pp.Source.ReviewRemoved,
			TitleHash:         sha256HexString(pp.RewrittenTitle),
			DescriptionHash:   sha256HexString(pp.RewrittenDesc),
		}
	}

	type tokenTarget struct {
		CheckpointNumber             int64  `json:"checkpoint_number"`
		DestinationCheckpointNumber  int64  `json:"destination_checkpoint_number"`
		Ordinal                      int64  `json:"ordinal"`
		TargetNumber                 int64  `json:"target_number"`
		DestinationTargetNumber      int64  `json:"destination_target_number"`
		Missing                      bool   `json:"missing"`
		DestinationSelectedReference string `json:"destination_selected_reference"`
		Reason                       string `json:"reason"`
		TitleHash                    string `json:"title_sha256"`
		DescriptionHash              string `json:"description_sha256"`
	}
	var tTargets []tokenTarget
	for _, cp := range plan.ReviewCheckpoints {
		for _, t := range cp.Targets {
			tTargets = append(tTargets, tokenTarget{
				CheckpointNumber:             cp.SourceNumber,
				DestinationCheckpointNumber:  cp.DestinationNumber,
				Ordinal:                      t.Ordinal,
				TargetNumber:                 t.SourceTargetNumber,
				DestinationTargetNumber:      t.DestinationTargetNumber,
				Missing:                      t.Missing,
				DestinationSelectedReference: t.DestinationSelectedReference,
				Reason:                       t.Reason,
				TitleHash:                    sha256HexString(t.RewrittenTitle),
				DescriptionHash:              sha256HexString(t.RewrittenDescription),
			})
		}
	}

	// Bind referenced live destination rows (both --map-ref targets and omitted
	// reference spelling lookups, including absence sentinels).
	type tokenRefRow struct {
		Role                   string              `json:"role"`
		Spelling               string              `json:"spelling"`
		Exists                 bool                `json:"exists"`
		ProjectID              int64               `json:"project_id,omitempty"`
		ProjectCode            string              `json:"project_code,omitempty"`
		Number                 int64               `json:"number,omitempty"`
		Kind                   domain.PelletKind   `json:"kind,omitempty"`
		Status                 domain.PelletStatus `json:"status,omitempty"`
		ImplementationRevision int64               `json:"implementation_revision,omitempty"`
		UpdatedAt              string              `json:"updated_at,omitempty"`
	}
	var refRows []tokenRefRow
	for _, mr := range plan.Options.MapRefs {
		live := dest.LivePellets[storage.ImportPelletKey{
			ProjectID: dest.ProjectID,
			Number:    mr.DestinationNumber,
		}]
		refRows = append(refRows, tokenRefRow{
			Role:                   "map_ref_target",
			Spelling:               mr.DestinationID,
			Exists:                 true,
			ProjectID:              live.ProjectID,
			ProjectCode:            live.ProjectCode,
			Number:                 live.Number,
			Kind:                   live.Kind,
			Status:                 live.Status,
			ImplementationRevision: live.ImplementationRevision,
			UpdatedAt:              formatTransferTimestamp(live.UpdatedAt),
		})
	}
	omittedKeys := make([]domain.PelletReference, 0, len(omittedLookupKeys))
	for ref := range omittedLookupKeys {
		omittedKeys = append(omittedKeys, ref)
	}
	slices.SortFunc(omittedKeys, func(a, b domain.PelletReference) int {
		if a.ProjectCode != b.ProjectCode {
			return strings.Compare(a.ProjectCode, b.ProjectCode)
		}
		if a.Number < b.Number {
			return -1
		}
		if a.Number > b.Number {
			return 1
		}
		return 0
	})
	for _, ref := range omittedKeys {
		row := tokenRefRow{
			Role:     "omitted_spelling_check",
			Spelling: ref.String(),
		}
		if target, ok := dest.CodeToProject[ref.ProjectCode]; ok {
			if live, exists := dest.LivePellets[storage.ImportPelletKey{
				ProjectID: target.ProjectID,
				Number:    ref.Number,
			}]; exists {
				row.Exists = true
				row.ProjectID = live.ProjectID
				row.ProjectCode = live.ProjectCode
				row.Number = live.Number
				row.Kind = live.Kind
				row.Status = live.Status
				row.ImplementationRevision = live.ImplementationRevision
				row.UpdatedAt = formatTransferTimestamp(live.UpdatedAt)
			}
		}
		refRows = append(refRows, row)
	}

	payload := struct {
		Version                int                           `json:"version"`
		FileDigest             string                        `json:"file_digest"`
		ExportUUID             string                        `json:"export_uuid"`
		DestinationDatabaseID  string                        `json:"destination_database_id"`
		DestinationProjectID   int64                         `json:"destination_project_id"`
		DestinationProject     string                        `json:"destination_project"`
		NextPelletNumberBefore int64                         `json:"next_pellet_number_before"`
		NextPelletNumberAfter  int64                         `json:"next_pellet_number_after"`
		PreserveEmptyCounts    *[2]int                       `json:"preserve_empty_counts,omitempty"`
		ExistingMaxPriority    *int64                        `json:"existing_max_priority"`
		Queue                  storage.ImportQueuePlan       `json:"queue"`
		Options                storage.ImportResolvedOptions `json:"options"`
		Reservations           []storage.ImportReservation   `json:"reservations"`
		Groups                 []tokenGroup                  `json:"groups"`
		Pellets                []tokenPellet                 `json:"pellets"`
		Targets                []tokenTarget                 `json:"targets"`
		ReferencedRows         []tokenRefRow                 `json:"referenced_rows"`
	}{
		Version:                1,
		FileDigest:             plan.FileDigest,
		ExportUUID:             plan.ExportUUID,
		DestinationDatabaseID:  plan.DestinationDatabaseID,
		DestinationProjectID:   plan.DestinationProjectID,
		DestinationProject:     plan.DestinationProject,
		NextPelletNumberBefore: plan.NextPelletNumberBefore,
		NextPelletNumberAfter:  plan.NextPelletNumberAfter,
		ExistingMaxPriority:    dest.ExistingMaxPriority,
		Queue:                  plan.Queue,
		Options:                plan.Options,
		Reservations:           plan.Reservations,
		Groups:                 tGroups,
		Pellets:                tPellets,
		Targets:                tTargets,
		ReferencedRows:         refRows,
	}
	if plan.Options.PreserveNumbers {
		counts := [2]int{dest.ExistingPelletCount, len(dest.Groups)}
		payload.PreserveEmptyCounts = &counts
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return "", domain.WrapError(domain.Unexpected, "internal_error", "could not compute import plan token", nil, err)
	}
	sum := sha256.Sum256(encoded)
	return "imp_" + hex.EncodeToString(sum[:]), nil
}

func importStorageError(action string, err error) error {
	if stable := stableDatabaseError(action, err); stable != nil {
		return stable
	}
	return domain.WrapError(
		domain.Storage,
		"import_storage_failed",
		"could not read destination data for import preview",
		nil,
		fmt.Errorf("%s: %w", action, err),
	)
}
