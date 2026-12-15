package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

//go:embed transfer_schema.sql
var transferSchemaSQL string

const sqliteHeaderMagic = "SQLite format 3\x00"

var transferSchemaContract struct {
	sync.Once
	objects []schemaObjectDefinition
	err     error
}

// TransferExporter reads one consistent export snapshot from a live Pellets
// SQLite database without mutating it.
type TransferExporter struct {
	db *sql.DB
}

func OpenTransferExporter(ctx context.Context, databasePath string) (*TransferExporter, error) {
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
	return &TransferExporter{db: db}, nil
}

func openLiveExportDB(ctx context.Context, databasePath string, latest int) (*sql.DB, error) {
	useReadOnlyMode := false
	if walInfo, err := os.Stat(databasePath + "-wal"); err == nil && walInfo.Size() > 0 {
		// An active or uncheckpointed WAL already exists; open with mode=ro so
		// closing the exporter can never checkpoint WAL frames into the source.
		useReadOnlyMode = true
	}

	if !useReadOnlyMode {
		dsn, err := queryOnlyDataSourceName(databasePath)
		if err != nil {
			return nil, domain.WrapError(domain.Storage, "database_open_failed", "could not open database read-only", nil, err)
		}
		db, err := openVerifiedLiveExportDB(ctx, dsn, latest)
		if err == nil {
			return db, nil
		}
		if !shouldFallbackToReadOnlyMode(databasePath, err) {
			return nil, err
		}
	}

	roDSN, err := readOnlyDataSourceName(databasePath)
	if err != nil {
		return nil, domain.WrapError(domain.Storage, "database_open_failed", "could not open database read-only", nil, err)
	}
	return openVerifiedLiveExportDB(ctx, roDSN, latest)
}

func queryOnlyDataSourceName(databasePath string) (string, error) {
	u, err := absoluteFileURL(databasePath)
	if err != nil {
		return "", err
	}
	query := u.Query()
	query.Set("mode", "rw")
	query.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeoutMilliseconds))
	query.Add("_pragma", "foreign_keys(ON)")
	query.Add("_pragma", "query_only(ON)")
	query.Add("_pragma", "trusted_schema(OFF)")
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func shouldFallbackToReadOnlyMode(databasePath string, openErr error) bool {
	if domain.PublicError(openErr).Code != "database_open_failed" {
		return false
	}
	info, err := os.Stat(databasePath)
	return err == nil && info.Mode().IsRegular()
}

func openVerifiedLiveExportDB(ctx context.Context, dsn string, latest int) (*sql.DB, error) {
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, domain.WrapError(domain.Storage, "database_open_failed", "could not open database read-only", nil, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := verifyLiveExportDatabaseReadOnly(ctx, db, latest); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func verifyLiveExportDatabaseReadOnly(ctx context.Context, db *sql.DB, latest int) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		if stable := stableDatabaseError("open export database connection", err); stable != nil {
			return stable
		}
		return domain.WrapError(domain.Storage, "database_open_failed", "could not open database read-only", nil, err)
	}
	defer conn.Close()

	runtimeChecks := []struct {
		pragma string
		want   int
	}{
		{pragma: "query_only", want: 1},
		{pragma: "trusted_schema", want: 0},
		{pragma: "foreign_keys", want: 1},
		{pragma: "busy_timeout", want: busyTimeoutMilliseconds},
	}
	for _, check := range runtimeChecks {
		var got int
		if err := conn.QueryRowContext(ctx, "PRAGMA "+check.pragma).Scan(&got); err != nil {
			return runtimeError("read PRAGMA "+check.pragma, err)
		}
		if got != check.want {
			return runtimeError("verify PRAGMA "+check.pragma, fmt.Errorf("got %d, want %d", got, check.want))
		}
	}

	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return exportStorageError("begin schema inspection", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()

	version, err := currentSchemaVersion(ctx, conn)
	if err != nil {
		if stable := stableDatabaseError("read database schema version", err); stable != nil {
			return stable
		}
		return domain.WrapError(domain.Storage, "database_open_failed", "could not verify database version", nil, err)
	}
	if err := validateSchemaVersion(version, latest); err != nil {
		return err
	}
	if version != latest {
		return domain.NewError(
			domain.Storage,
			"schema_version_unsupported",
			"export requires the current database schema; upgrade the database before exporting",
			map[string]any{"database_version": version, "supported_version": latest},
		)
	}
	if err := verifyDatabaseIntegrity(ctx, conn); err != nil {
		return err
	}
	if err := verifyCurrentSchema(ctx, conn, migrations, version, latest); err != nil {
		return err
	}
	if err := verifyForeignKeys(ctx, conn); err != nil {
		if stable := stableDatabaseError("verify foreign keys", err); stable != nil {
			return stable
		}
		return databaseCorruptError("verify foreign keys", err)
	}
	return nil
}

func (exporter *TransferExporter) Close() error { return exporter.db.Close() }

type liveExportGroup struct {
	id      int64
	name    string
	context string
}

type liveExportPellet struct {
	number          int64
	groupRecordID   *int64
	kind            domain.PelletKind
	title           string
	description     string
	externalID      *string
	model           *string
	reasoningEffort *string
	status          domain.PelletStatus
	priority        *int64
	reviewRemoved   bool
	createdAt       time.Time
	updatedAt       time.Time
	completedAt     *time.Time
}

type liveExportTarget struct {
	checkpointNumber  int64
	ordinal           int64
	targetNumber      int64
	targetMissing     bool
	selectedReference string
	title             string
	description       string
	externalID        *string
	groupName         *string
}

// PlanExport captures one consistent read snapshot of the selected project
// records, computes review-target completeness, unresolved mentions, private
// group context exposure, and deterministic file-local keys/ranks.
func (exporter *TransferExporter) PlanExport(
	ctx context.Context,
	projectSelector storage.ExportProjectSelector,
	selection storage.ExportSelection,
) (storage.ExportPlan, error) {
	if err := validateExportSelection(selection); err != nil {
		return storage.ExportPlan{}, err
	}

	conn, err := exporter.db.Conn(ctx)
	if err != nil {
		return storage.ExportPlan{}, exportStorageError("open export connection", err)
	}
	defer conn.Close()

	// Use one deferred read transaction so project code, redirects, counter,
	// groups, pellets, targets, and removals all come from the exact same WAL
	// read snapshot.
	if _, err := conn.ExecContext(ctx, "BEGIN"); err != nil {
		return storage.ExportPlan{}, exportStorageError("begin export snapshot", err)
	}
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()

	projectID, canonicalCode, nextNumber, err := resolveExportProject(ctx, conn, projectSelector)
	if err != nil {
		return storage.ExportPlan{}, err
	}

	aliases, err := loadExportAliases(ctx, conn, projectID)
	if err != nil {
		return storage.ExportPlan{}, err
	}

	allowedCodes := make(map[string]bool, 1+len(aliases))
	allowedCodes[canonicalCode] = true
	for _, alias := range aliases {
		allowedCodes[alias] = true
	}
	for _, ref := range selection.Pellets {
		if !allowedCodes[ref.ProjectCode] {
			return storage.ExportPlan{}, domain.NewError(
				domain.Usage,
				"reference_project_mismatch",
				"the pellet reference belongs to a different logical project",
				map[string]any{
					"reference":         ref.String(),
					"reference_project": ref.ProjectCode,
					"source_project":    canonicalCode,
				},
			)
		}
	}

	groupsByID := make(map[int64]liveExportGroup)
	explicitGroups := make(map[int64]bool)
	groupCarriers := make(map[int64]map[int64]bool)
	pelletsByNumber := make(map[int64]liveExportPellet)
	addedTargetNumbers := make(map[int64]bool)

	addGroupIfNeeded := func(groupID int64, carrierPellet *int64) error {
		if _, exists := groupsByID[groupID]; !exists {
			group, loadErr := loadLiveExportGroupByID(ctx, conn, projectID, groupID)
			if loadErr != nil {
				return loadErr
			}
			groupsByID[groupID] = group
		}
		if carrierPellet != nil && !explicitGroups[groupID] {
			if groupCarriers[groupID] == nil {
				groupCarriers[groupID] = make(map[int64]bool)
			}
			groupCarriers[groupID][*carrierPellet] = true
		}
		return nil
	}

	if selection.All {
		allGroups, err := loadAllLiveExportGroups(ctx, conn, projectID)
		if err != nil {
			return storage.ExportPlan{}, err
		}
		for _, g := range allGroups {
			groupsByID[g.id] = g
			explicitGroups[g.id] = true
		}
		allPellets, err := loadAllLiveExportPellets(ctx, conn, projectID)
		if err != nil {
			return storage.ExportPlan{}, err
		}
		for _, p := range allPellets {
			pelletsByNumber[p.number] = p
		}
	} else {
		seenGroupNames := make(map[string]bool, len(selection.Groups))
		for _, groupName := range selection.Groups {
			if seenGroupNames[groupName] {
				continue
			}
			seenGroupNames[groupName] = true
			group, err := loadLiveExportGroupByName(ctx, conn, projectID, canonicalCode, groupName)
			if err != nil {
				return storage.ExportPlan{}, err
			}
			groupsByID[group.id] = group
			explicitGroups[group.id] = true
			delete(groupCarriers, group.id)

			members, err := loadLiveExportPelletsByGroup(ctx, conn, projectID, group.id)
			if err != nil {
				return storage.ExportPlan{}, err
			}
			for _, member := range members {
				pelletsByNumber[member.number] = member
			}
		}

		seenPelletNumbers := make(map[int64]bool, len(selection.Pellets))
		for _, ref := range selection.Pellets {
			if seenPelletNumbers[ref.Number] {
				continue
			}
			seenPelletNumbers[ref.Number] = true
			pellet, exists := pelletsByNumber[ref.Number]
			if !exists {
				var loadErr error
				pellet, loadErr = loadLiveExportPelletByNumber(ctx, conn, projectID, canonicalCode, ref.Number)
				if loadErr != nil {
					return storage.ExportPlan{}, loadErr
				}
				pelletsByNumber[pellet.number] = pellet
			}
			if pellet.groupRecordID != nil {
				number := pellet.number
				if err := addGroupIfNeeded(*pellet.groupRecordID, &number); err != nil {
					return storage.ExportPlan{}, err
				}
			}
		}
	}

	checkpointNumbers := make([]int64, 0)
	for _, pellet := range pelletsByNumber {
		if pellet.kind == domain.PelletReviewCheckpoint {
			checkpointNumbers = append(checkpointNumbers, pellet.number)
		}
	}
	slices.Sort(checkpointNumbers)

	targets := make([]liveExportTarget, 0)
	omittedByTarget := make(map[int64][]int64)
	missingTargetCount := 0

	for _, checkpointNumber := range checkpointNumbers {
		cpTargets, err := loadLiveExportTargets(ctx, conn, projectID, checkpointNumber)
		if err != nil {
			return storage.ExportPlan{}, err
		}
		for _, target := range cpTargets {
			targets = append(targets, target)
			if target.targetMissing {
				missingTargetCount++
				continue
			}
			if _, selected := pelletsByNumber[target.targetNumber]; selected {
				continue
			}
			if selection.IncludeTargets {
				targetPellet, err := loadLiveExportPelletByNumber(ctx, conn, projectID, canonicalCode, target.targetNumber)
				if err != nil {
					return storage.ExportPlan{}, err
				}
				pelletsByNumber[targetPellet.number] = targetPellet
				addedTargetNumbers[targetPellet.number] = true
				if targetPellet.groupRecordID != nil {
					number := targetPellet.number
					if err := addGroupIfNeeded(*targetPellet.groupRecordID, &number); err != nil {
						return storage.ExportPlan{}, err
					}
				}
			} else {
				omittedByTarget[target.targetNumber] = append(omittedByTarget[target.targetNumber], checkpointNumber)
			}
		}
	}

	// End read snapshot transaction cleanly.
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return storage.ExportPlan{}, exportStorageError("finish export snapshot", err)
	}

	return buildExportPlan(
		canonicalCode,
		selection.All,
		nextNumber,
		aliases,
		groupsByID,
		explicitGroups,
		groupCarriers,
		pelletsByNumber,
		targets,
		addedTargetNumbers,
		omittedByTarget,
		missingTargetCount,
	), nil
}

func validateExportSelection(selection storage.ExportSelection) error {
	if !selection.All && len(selection.Groups) == 0 && len(selection.Pellets) == 0 {
		return domain.NewError(
			domain.Usage,
			"missing_selection",
			"export requires --all or at least one --group or --pellet selector",
			nil,
		)
	}
	if selection.All && len(selection.Groups) > 0 {
		return domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--all and --group are mutually exclusive",
			map[string]any{"flags": []string{"--all", "--group"}},
		)
	}
	if selection.All && len(selection.Pellets) > 0 {
		return domain.NewError(
			domain.Usage,
			"conflicting_flags",
			"--all and --pellet are mutually exclusive",
			map[string]any{"flags": []string{"--all", "--pellet"}},
		)
	}
	for _, name := range selection.Groups {
		if err := storage.ValidateGroupName(name); err != nil {
			return err
		}
	}
	for _, ref := range selection.Pellets {
		if _, err := domain.ParsePelletReference(ref.String()); err != nil {
			return err
		}
	}
	return nil
}

func resolveExportProject(
	ctx context.Context,
	conn *sql.Conn,
	selector storage.ExportProjectSelector,
) (int64, string, int64, error) {
	var projectID int64
	var code string
	var nextNumber int64
	var err error

	switch {
	case selector.Code != "":
		if err := domain.ValidateProjectCode(selector.Code); err != nil {
			return 0, "", 0, err
		}
		err = conn.QueryRowContext(ctx, `
			SELECT p.project_id, p.code, p.next_pellet_number
			FROM projects AS p
			WHERE p.code = ?
			UNION ALL
			SELECT p.project_id, p.code, p.next_pellet_number
			FROM project_code_redirects AS r
			JOIN projects AS p ON p.project_id = r.project_id
			WHERE r.code = ?
			LIMIT 1`, selector.Code, selector.Code).Scan(&projectID, &code, &nextNumber)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", 0, projectNotFound(map[string]any{"code": selector.Code})
		}
	case selector.GitCommonDir != nil:
		if err := validateStoredLocalPath("git_common_dir", *selector.GitCommonDir); err != nil {
			return 0, "", 0, err
		}
		err = conn.QueryRowContext(ctx, `
			SELECT project_id, code, next_pellet_number
			FROM projects
			WHERE git_common_dir_relative = ? AND git_common_dir = ?`,
			boolInt(selector.GitCommonDir.Relative), selector.GitCommonDir.Value).Scan(&projectID, &code, &nextNumber)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, "", 0, projectNotFound(map[string]any{"git_common_dir": selector.GitCommonDir.Value})
		}
	default:
		return 0, "", 0, domain.NewError(domain.Unexpected, "internal_error", "export project selector is empty", nil)
	}
	if err != nil {
		return 0, "", 0, exportStorageError("resolve source project", err)
	}
	return projectID, code, nextNumber, nil
}

func loadExportAliases(ctx context.Context, conn *sql.Conn, projectID int64) ([]string, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT code
		FROM project_code_redirects
		WHERE project_id = ?
		ORDER BY code ASC`, projectID)
	if err != nil {
		return nil, exportStorageError("read project aliases", err)
	}
	defer rows.Close()
	aliases := make([]string, 0)
	for rows.Next() {
		var code string
		if err := rows.Scan(&code); err != nil {
			return nil, exportStorageError("scan project alias", err)
		}
		aliases = append(aliases, code)
	}
	if err := rows.Err(); err != nil {
		return nil, exportStorageError("read project aliases", err)
	}
	return aliases, nil
}

func loadAllLiveExportGroups(ctx context.Context, conn *sql.Conn, projectID int64) ([]liveExportGroup, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT group_id, name, context
		FROM groups
		WHERE project_id = ?
		ORDER BY name COLLATE BINARY ASC`, projectID)
	if err != nil {
		return nil, exportStorageError("read project groups", err)
	}
	defer rows.Close()
	groups := make([]liveExportGroup, 0)
	for rows.Next() {
		var g liveExportGroup
		if err := rows.Scan(&g.id, &g.name, &g.context); err != nil {
			return nil, exportStorageError("scan project group", err)
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, exportStorageError("read project groups", err)
	}
	return groups, nil
}

func loadLiveExportGroupByName(ctx context.Context, conn *sql.Conn, projectID int64, canonicalCode, name string) (liveExportGroup, error) {
	var g liveExportGroup
	err := conn.QueryRowContext(ctx, `
		SELECT group_id, name, context
		FROM groups
		WHERE project_id = ? AND name = ?`, projectID, name).Scan(&g.id, &g.name, &g.context)
	if errors.Is(err, sql.ErrNoRows) {
		return liveExportGroup{}, domain.NewError(
			domain.NotFound,
			"group_not_found",
			fmt.Sprintf("group %q was not found", name),
			map[string]any{"group": name, "project": canonicalCode},
		)
	}
	if err != nil {
		return liveExportGroup{}, exportStorageError("read group by name", err)
	}
	return g, nil
}

func loadLiveExportGroupByID(ctx context.Context, conn *sql.Conn, projectID, groupID int64) (liveExportGroup, error) {
	var g liveExportGroup
	err := conn.QueryRowContext(ctx, `
		SELECT group_id, name, context
		FROM groups
		WHERE project_id = ? AND group_id = ?`, projectID, groupID).Scan(&g.id, &g.name, &g.context)
	if err != nil {
		return liveExportGroup{}, exportStorageError("read group by id", err)
	}
	return g, nil
}

const liveExportPelletSelect = `
	SELECT p.number, p.group_record_id, p.kind, p.title, p.description,
	       p.external_id, p.model, p.reasoning_effort, p.status, p.priority,
	       CASE WHEN p.status = 'maybe_later' AND EXISTS (
	           SELECT 1 FROM review_checkpoint_removals AS r
	           WHERE r.project_id = p.project_id AND r.checkpoint_number = p.number
	       ) THEN 1 ELSE 0 END AS review_removed,
	       strftime('%Y-%m-%dT%H:%M:%fZ', p.created_at),
	       strftime('%Y-%m-%dT%H:%M:%fZ', p.updated_at),
	       strftime('%Y-%m-%dT%H:%M:%fZ', p.completed_at)
	FROM pellets AS p`

func scanLiveExportPellet(scanner interface{ Scan(...any) error }) (liveExportPellet, error) {
	var p liveExportPellet
	var groupRecordID sql.NullInt64
	var kindText string
	var externalID, model, effort sql.NullString
	var statusText string
	var priority sql.NullInt64
	var removedInt int
	var createdText, updatedText string
	var completedText sql.NullString

	if err := scanner.Scan(
		&p.number, &groupRecordID, &kindText, &p.title, &p.description,
		&externalID, &model, &effort, &statusText, &priority,
		&removedInt, &createdText, &updatedText, &completedText,
	); err != nil {
		return liveExportPellet{}, err
	}
	if groupRecordID.Valid {
		val := groupRecordID.Int64
		p.groupRecordID = &val
	}
	p.kind = domain.PelletKind(kindText)
	p.externalID = nullableTextPointer(externalID)
	p.model = nullableTextPointer(model)
	p.reasoningEffort = nullableTextPointer(effort)
	p.status = domain.PelletStatus(statusText)
	if priority.Valid {
		val := priority.Int64
		p.priority = &val
	}
	p.reviewRemoved = removedInt != 0

	var err error
	if p.createdAt, err = parseProjectTimestamp("pellet created_at", createdText); err != nil {
		return liveExportPellet{}, err
	}
	if p.updatedAt, err = parseProjectTimestamp("pellet updated_at", updatedText); err != nil {
		return liveExportPellet{}, err
	}
	if completedText.Valid {
		completedAt, parseErr := parseProjectTimestamp("pellet completed_at", completedText.String)
		if parseErr != nil {
			return liveExportPellet{}, parseErr
		}
		p.completedAt = &completedAt
	}
	return p, nil
}

func loadAllLiveExportPellets(ctx context.Context, conn *sql.Conn, projectID int64) ([]liveExportPellet, error) {
	rows, err := conn.QueryContext(ctx, liveExportPelletSelect+` WHERE p.project_id = ? ORDER BY p.number ASC`, projectID)
	if err != nil {
		return nil, exportStorageError("read project pellets", err)
	}
	defer rows.Close()
	pellets := make([]liveExportPellet, 0)
	for rows.Next() {
		p, scanErr := scanLiveExportPellet(rows)
		if scanErr != nil {
			return nil, exportStorageError("scan project pellet", scanErr)
		}
		pellets = append(pellets, p)
	}
	if err := rows.Err(); err != nil {
		return nil, exportStorageError("read project pellets", err)
	}
	return pellets, nil
}

func loadLiveExportPelletsByGroup(ctx context.Context, conn *sql.Conn, projectID, groupID int64) ([]liveExportPellet, error) {
	rows, err := conn.QueryContext(ctx, liveExportPelletSelect+` WHERE p.project_id = ? AND p.group_record_id = ? ORDER BY p.number ASC`, projectID, groupID)
	if err != nil {
		return nil, exportStorageError("read group pellets", err)
	}
	defer rows.Close()
	pellets := make([]liveExportPellet, 0)
	for rows.Next() {
		p, scanErr := scanLiveExportPellet(rows)
		if scanErr != nil {
			return nil, exportStorageError("scan group pellet", scanErr)
		}
		pellets = append(pellets, p)
	}
	if err := rows.Err(); err != nil {
		return nil, exportStorageError("read group pellets", err)
	}
	return pellets, nil
}

func loadLiveExportPelletByNumber(ctx context.Context, conn *sql.Conn, projectID int64, canonicalCode string, number int64) (liveExportPellet, error) {
	row := conn.QueryRowContext(ctx, liveExportPelletSelect+` WHERE p.project_id = ? AND p.number = ?`, projectID, number)
	p, err := scanLiveExportPellet(row)
	if errors.Is(err, sql.ErrNoRows) {
		return liveExportPellet{}, pelletNotFound(domain.PelletReference{ProjectCode: canonicalCode, Number: number})
	}
	if err != nil {
		return liveExportPellet{}, exportStorageError("read pellet", err)
	}
	return p, nil
}

func loadLiveExportTargets(ctx context.Context, conn *sql.Conn, projectID, checkpointNumber int64) ([]liveExportTarget, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT t.checkpoint_number, t.ordinal, t.target_number,
		       CASE WHEN target.number IS NULL THEN 1 ELSE 0 END AS target_missing,
		       t.selected_reference, t.title, t.description, t.external_id, t.group_id
		FROM review_checkpoint_targets AS t
		LEFT JOIN pellets AS target
		  ON target.project_id = t.project_id
		 AND target.number = t.target_number
		WHERE t.project_id = ? AND t.checkpoint_number = ?
		ORDER BY t.ordinal ASC`, projectID, checkpointNumber)
	if err != nil {
		return nil, exportStorageError("read review checkpoint targets", err)
	}
	defer rows.Close()
	targets := make([]liveExportTarget, 0)
	for rows.Next() {
		var t liveExportTarget
		var missingInt int
		var externalID, groupName sql.NullString
		if err := rows.Scan(
			&t.checkpointNumber, &t.ordinal, &t.targetNumber, &missingInt,
			&t.selectedReference, &t.title, &t.description, &externalID, &groupName,
		); err != nil {
			return nil, exportStorageError("scan review checkpoint target", err)
		}
		t.targetMissing = missingInt != 0
		t.externalID = nullableTextPointer(externalID)
		t.groupName = nullableTextPointer(groupName)
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, exportStorageError("read review checkpoint targets", err)
	}
	return targets, nil
}

func buildExportPlan(
	canonicalCode string,
	all bool,
	nextNumber int64,
	aliases []string,
	groupsByID map[int64]liveExportGroup,
	explicitGroups map[int64]bool,
	groupCarriers map[int64]map[int64]bool,
	pelletsByNumber map[int64]liveExportPellet,
	liveTargets []liveExportTarget,
	addedTargetNumbers map[int64]bool,
	omittedByTarget map[int64][]int64,
	missingTargetCount int,
) storage.ExportPlan {
	selectionMode := storage.TransferSelectionPartial
	var nextPtr *int64
	if all {
		selectionMode = storage.TransferSelectionAll
		n := nextNumber
		nextPtr = &n
	}

	// Deterministic file-local group keys sorted by exact binary name.
	sortedGroups := make([]liveExportGroup, 0, len(groupsByID))
	for _, g := range groupsByID {
		sortedGroups = append(sortedGroups, g)
	}
	slices.SortFunc(sortedGroups, func(a, b liveExportGroup) int {
		return strings.Compare(a.name, b.name)
	})
	groupIDToKey := make(map[int64]int64, len(sortedGroups))
	transferGroups := make([]storage.TransferGroup, len(sortedGroups))
	for i, g := range sortedGroups {
		key := int64(i + 1)
		groupIDToKey[g.id] = key
		transferGroups[i] = storage.TransferGroup{
			GroupKey: key,
			Name:     g.name,
			Context:  g.context,
		}
	}

	// Compute active queue ranks in authoritative source priority order.
	activePellets := make([]liveExportPellet, 0, len(pelletsByNumber))
	for _, p := range pelletsByNumber {
		if p.status == domain.PelletOpen || p.status == domain.PelletInProgress {
			activePellets = append(activePellets, p)
		}
	}
	slices.SortFunc(activePellets, func(a, b liveExportPellet) int {
		ap, bp := int64(0), int64(0)
		if a.priority != nil {
			ap = *a.priority
		}
		if b.priority != nil {
			bp = *b.priority
		}
		if ap != bp {
			if ap < bp {
				return -1
			}
			return 1
		}
		if a.number < b.number {
			return -1
		}
		if a.number > b.number {
			return 1
		}
		return 0
	})
	activeRankByNumber := make(map[int64]int64, len(activePellets))
	for i, p := range activePellets {
		activeRankByNumber[p.number] = int64(i + 1)
	}

	// Assemble sorted transfer pellets and counts.
	pelletNumbers := make([]int64, 0, len(pelletsByNumber))
	for num := range pelletsByNumber {
		pelletNumbers = append(pelletNumbers, num)
	}
	slices.Sort(pelletNumbers)

	transferPellets := make([]storage.TransferPellet, 0, len(pelletNumbers))
	memberCountByGroupID := make(map[int64]int, len(sortedGroups))
	var statusCounts storage.ExportStatusCounts
	var kindCounts storage.ExportKindCounts

	for _, num := range pelletNumbers {
		p := pelletsByNumber[num]
		var groupKey *int64
		if p.groupRecordID != nil {
			key := groupIDToKey[*p.groupRecordID]
			groupKey = &key
			memberCountByGroupID[*p.groupRecordID]++
		}
		var activeRank *int64
		if rank, ok := activeRankByNumber[p.number]; ok {
			r := rank
			activeRank = &r
		}
		transferPellets = append(transferPellets, storage.TransferPellet{
			SourceNumber:    p.number,
			GroupKey:        groupKey,
			Kind:            p.kind,
			Title:           p.title,
			Description:     p.description,
			ExternalID:      p.externalID,
			Model:           p.model,
			ReasoningEffort: p.reasoningEffort,
			Status:          p.status,
			ActiveRank:      activeRank,
			ReviewRemoved:   p.reviewRemoved,
			CreatedAt:       p.createdAt,
			UpdatedAt:       p.updatedAt,
			CompletedAt:     p.completedAt,
		})
		switch p.status {
		case domain.PelletOpen:
			statusCounts.Open++
		case domain.PelletInProgress:
			statusCounts.InProgress++
		case domain.PelletClosed:
			statusCounts.Closed++
		case domain.PelletMaybeLater:
			statusCounts.MaybeLater++
		}
		switch p.kind {
		case domain.PelletOrdinary:
			kindCounts.Ordinary++
		case domain.PelletReviewCheckpoint:
			kindCounts.ReviewCheckpoint++
		}
	}

	// Assemble sorted targets.
	slices.SortFunc(liveTargets, func(a, b liveExportTarget) int {
		if a.checkpointNumber != b.checkpointNumber {
			if a.checkpointNumber < b.checkpointNumber {
				return -1
			}
			return 1
		}
		if a.ordinal < b.ordinal {
			return -1
		}
		if a.ordinal > b.ordinal {
			return 1
		}
		return 0
	})
	transferTargets := make([]storage.TransferTarget, len(liveTargets))
	for i, t := range liveTargets {
		transferTargets[i] = storage.TransferTarget{
			CheckpointNumber:  t.checkpointNumber,
			Ordinal:           t.ordinal,
			TargetNumber:      t.targetNumber,
			TargetMissing:     t.targetMissing,
			SelectedReference: t.selectedReference,
			Title:             t.title,
			Description:       t.description,
			ExternalID:        t.externalID,
			GroupName:         t.groupName,
		}
	}

	// Group summaries & private context exposure.
	groupSummaries := make([]storage.ExportGroupSummary, 0, len(sortedGroups))
	privateContexts := make([]storage.ExportPrivateContext, 0)
	warnings := make([]string, 0)

	for _, g := range sortedGroups {
		explicit := explicitGroups[g.id]
		var carriedBy []string
		if !explicit {
			carriers := make([]int64, 0, len(groupCarriers[g.id]))
			for num := range groupCarriers[g.id] {
				carriers = append(carriers, num)
			}
			slices.Sort(carriers)
			carriedBy = make([]string, len(carriers))
			for i, num := range carriers {
				carriedBy[i] = domain.PelletReference{ProjectCode: canonicalCode, Number: num}.String()
			}
		}
		groupSummaries = append(groupSummaries, storage.ExportGroupSummary{
			Name:         g.name,
			ContextBytes: len(g.context),
			MemberCount:  memberCountByGroupID[g.id],
			Explicit:     explicit,
			CarriedBy:    carriedBy,
		})
		if len(g.context) > 0 {
			privateContexts = append(privateContexts, storage.ExportPrivateContext{
				Group:        g.name,
				ContextBytes: len(g.context),
				Implicit:     !explicit,
				CarriedBy:    carriedBy,
			})
			if !explicit {
				warnings = append(warnings, fmt.Sprintf(
					"group %q carries %d bytes of shared context via %s; inspect before sharing",
					g.name, len(g.context), strings.Join(carriedBy, ", "),
				))
			}
		}
	}

	// Added targets.
	addedNums := make([]int64, 0, len(addedTargetNumbers))
	for num := range addedTargetNumbers {
		addedNums = append(addedNums, num)
	}
	slices.Sort(addedNums)
	addedTargets := make([]string, len(addedNums))
	for i, num := range addedNums {
		addedTargets[i] = domain.PelletReference{ProjectCode: canonicalCode, Number: num}.String()
	}

	// Omitted surviving targets.
	omittedNums := make([]int64, 0, len(omittedByTarget))
	for num := range omittedByTarget {
		omittedNums = append(omittedNums, num)
	}
	slices.Sort(omittedNums)
	omittedTargets := make([]storage.ExportOmittedTarget, len(omittedNums))
	for i, num := range omittedNums {
		cpNums := append([]int64(nil), omittedByTarget[num]...)
		slices.Sort(cpNums)
		cpNums = slices.Compact(cpNums)
		cpRefs := make([]string, len(cpNums))
		for j, cp := range cpNums {
			cpRefs[j] = domain.PelletReference{ProjectCode: canonicalCode, Number: cp}.String()
		}
		omittedTargets[i] = storage.ExportOmittedTarget{
			Target:      domain.PelletReference{ProjectCode: canonicalCode, Number: num}.String(),
			Checkpoints: cpRefs,
		}
	}
	if len(omittedTargets) > 0 {
		warnings = append([]string{fmt.Sprintf(
			"%d surviving review target(s) are omitted from this selection; re-run with --include-targets to include them",
			len(omittedTargets),
		)}, warnings...)
	}

	// Scan exported text for unresolved source mentions.
	unresolvedMentions := scanExportUnresolvedMentions(
		canonicalCode,
		aliases,
		transferGroups,
		transferPellets,
		transferTargets,
		pelletsByNumber,
	)

	snapshot := storage.TransferSnapshot{
		Manifest: storage.TransferManifest{
			FormatVersion:    storage.TransferFormatVersion,
			SourceCode:       canonicalCode,
			SelectionMode:    selectionMode,
			NextPelletNumber: nextPtr,
		},
		Aliases: aliases,
		Groups:  transferGroups,
		Pellets: transferPellets,
		Targets: transferTargets,
	}

	return storage.ExportPlan{
		Snapshot:           snapshot,
		CountsByStatus:     statusCounts,
		CountsByKind:       kindCounts,
		MissingTargetCount: missingTargetCount,
		Groups:             groupSummaries,
		AddedTargets:       addedTargets,
		OmittedTargets:     omittedTargets,
		UnresolvedMentions: unresolvedMentions,
		PrivateContext:     privateContexts,
		Warnings:           warnings,
	}
}

func scanExportUnresolvedMentions(
	canonicalCode string,
	aliases []string,
	groups []storage.TransferGroup,
	pellets []storage.TransferPellet,
	targets []storage.TransferTarget,
	included map[int64]liveExportPellet,
) []storage.ExportUnresolvedMention {
	scanCodes := make([]string, 0, 1+len(aliases))
	scanCodes = append(scanCodes, canonicalCode)
	scanCodes = append(scanCodes, aliases...)

	type mentionAcc struct {
		tokens  map[string]bool
		sources map[string]bool
	}
	acc := make(map[int64]*mentionAcc)

	record := func(text, sourceLabel string) {
		for _, match := range domain.ScanPelletReferences(text, scanCodes) {
			if _, ok := included[match.Reference.Number]; ok {
				continue
			}
			entry := acc[match.Reference.Number]
			if entry == nil {
				entry = &mentionAcc{
					tokens:  make(map[string]bool),
					sources: make(map[string]bool),
				}
				acc[match.Reference.Number] = entry
			}
			entry.tokens[match.Token] = true
			entry.sources[sourceLabel] = true
		}
	}

	for _, g := range groups {
		record(g.Context, fmt.Sprintf("group:%s:context", g.Name))
	}
	for _, p := range pellets {
		ref := domain.PelletReference{ProjectCode: canonicalCode, Number: p.SourceNumber}.String()
		record(p.Title, fmt.Sprintf("pellet:%s:title", ref))
		record(p.Description, fmt.Sprintf("pellet:%s:description", ref))
	}
	for _, t := range targets {
		cpRef := domain.PelletReference{ProjectCode: canonicalCode, Number: t.CheckpointNumber}.String()
		tgtRef := domain.PelletReference{ProjectCode: canonicalCode, Number: t.TargetNumber}.String()
		record(t.Title, fmt.Sprintf("checkpoint:%s:target:%s:title", cpRef, tgtRef))
		record(t.Description, fmt.Sprintf("checkpoint:%s:target:%s:description", cpRef, tgtRef))
	}

	numbers := make([]int64, 0, len(acc))
	for num := range acc {
		numbers = append(numbers, num)
	}
	slices.Sort(numbers)

	result := make([]storage.ExportUnresolvedMention, len(numbers))
	for i, num := range numbers {
		entry := acc[num]
		tokens := make([]string, 0, len(entry.tokens))
		for token := range entry.tokens {
			tokens = append(tokens, token)
		}
		slices.Sort(tokens)
		sources := make([]string, 0, len(entry.sources))
		for src := range entry.sources {
			sources = append(sources, src)
		}
		slices.Sort(sources)
		result[i] = storage.ExportUnresolvedMention{
			Reference: domain.PelletReference{ProjectCode: canonicalCode, Number: num}.String(),
			Tokens:    tokens,
			Sources:   sources,
		}
	}
	return result
}

// WriteTransferFile writes a fresh, standalone, rollback-journal SQLite
// transfer database to a temporary file in the destination directory, verifies
// integrity and zero freelist pages, closes it, and atomically publishes it at
// destPath without overwriting an existing path.
func WriteTransferFile(ctx context.Context, destPath string, snapshot storage.TransferSnapshot) (storage.TransferManifest, error) {
	if destPath == "" {
		return storage.TransferManifest{}, domain.NewError(domain.Usage, "missing_export_path", "export requires a destination file path", nil)
	}
	absoluteDest, err := filepath.Abs(destPath)
	if err != nil {
		return storage.TransferManifest{}, exportWriteError(destPath, err)
	}
	absoluteDest = filepath.Clean(absoluteDest)

	if snapshot.Manifest.ExportUUID == "" {
		generated, uuidErr := storage.NewTransferUUID()
		if uuidErr != nil {
			return storage.TransferManifest{}, exportWriteError(destPath, uuidErr)
		}
		snapshot.Manifest.ExportUUID = generated
	}
	if snapshot.Manifest.FormatVersion == 0 {
		snapshot.Manifest.FormatVersion = storage.TransferFormatVersion
	}
	if snapshot.Manifest.ExportedAt.IsZero() {
		snapshot.Manifest.ExportedAt = time.Now().UTC().Truncate(time.Millisecond)
	} else {
		snapshot.Manifest.ExportedAt = snapshot.Manifest.ExportedAt.UTC().Truncate(time.Millisecond)
	}

	if err := ValidateTransferSnapshot(snapshot); err != nil {
		return storage.TransferManifest{}, err
	}

	if err := preflightExportDestination(absoluteDest); err != nil {
		return storage.TransferManifest{}, err
	}

	parentDir := filepath.Dir(absoluteDest)
	tempFile, err := os.CreateTemp(parentDir, ".pl-export-*.tmp")
	if err != nil {
		return storage.TransferManifest{}, exportWriteError(absoluteDest, err)
	}
	tempPath := tempFile.Name()
	if err := tempFile.Close(); err != nil {
		cleanupTransferFiles(tempPath)
		return storage.TransferManifest{}, exportWriteError(absoluteDest, err)
	}
	published := false
	defer func() {
		if !published {
			cleanupTransferFiles(tempPath)
		}
	}()

	if err := writeTransferSQLite(ctx, tempPath, snapshot); err != nil {
		return storage.TransferManifest{}, err
	}

	for _, companion := range transferCompanionPaths(tempPath) {
		if _, statErr := os.Lstat(companion); statErr == nil {
			return storage.TransferManifest{}, exportWriteError(absoluteDest, fmt.Errorf("unexpected SQLite companion file %s remained after close", filepath.Base(companion)))
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return storage.TransferManifest{}, exportWriteError(absoluteDest, statErr)
		}
	}

	if err := syncFile(tempPath); err != nil {
		return storage.TransferManifest{}, exportWriteError(absoluteDest, err)
	}

	if err := publishFileExclusive(tempPath, absoluteDest); err != nil {
		return storage.TransferManifest{}, err
	}
	published = true
	return snapshot.Manifest, nil
}

func preflightExportDestination(absoluteDest string) error {
	if _, err := os.Lstat(absoluteDest); err == nil {
		return exportPathExistsError(absoluteDest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return exportWriteError(absoluteDest, err)
	}
	for _, companion := range transferCompanionPaths(absoluteDest) {
		if _, err := os.Lstat(companion); err == nil {
			return domain.NewError(
				domain.Conflict,
				"export_companion_exists",
				"a SQLite companion path already exists for the export destination",
				map[string]any{"path": absoluteDest, "companion_path": companion},
			)
		} else if !errors.Is(err, os.ErrNotExist) {
			return exportWriteError(absoluteDest, err)
		}
	}
	parentDir := filepath.Dir(absoluteDest)
	parentInfo, err := os.Stat(parentDir)
	if err != nil {
		return exportWriteError(absoluteDest, err)
	}
	if !parentInfo.IsDir() {
		return exportWriteError(absoluteDest, errors.New("export destination parent is not a directory"))
	}
	return nil
}

func writeTransferSQLite(ctx context.Context, path string, snapshot storage.TransferSnapshot) error {
	dsn, err := transferWriteDSN(path)
	if err != nil {
		return exportWriteError(path, err)
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return exportWriteError(path, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return exportWriteError(path, err)
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "PRAGMA journal_mode = DELETE"); err != nil {
		return exportWriteError(path, fmt.Errorf("set journal_mode DELETE: %w", err))
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", storage.TransferApplicationID)); err != nil {
		return exportWriteError(path, fmt.Errorf("set application_id: %w", err))
	}
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", storage.TransferFormatVersion)); err != nil {
		return exportWriteError(path, fmt.Errorf("set user_version: %w", err))
	}

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return exportWriteError(path, fmt.Errorf("begin transfer write: %w", err))
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), "ROLLBACK")
		}
	}()

	if _, err := conn.ExecContext(ctx, transferSchemaSQL); err != nil {
		return exportWriteError(path, fmt.Errorf("create transfer schema: %w", err))
	}

	if _, err := conn.ExecContext(ctx, `
		INSERT INTO manifest(singleton, export_uuid, format_version, exported_at, source_code, selection_mode, next_pellet_number)
		VALUES (1, ?, ?, ?, ?, ?, ?)`,
		snapshot.Manifest.ExportUUID,
		snapshot.Manifest.FormatVersion,
		formatTransferTimestamp(snapshot.Manifest.ExportedAt),
		snapshot.Manifest.SourceCode,
		string(snapshot.Manifest.SelectionMode),
		nullableInt64Value(snapshot.Manifest.NextPelletNumber),
	); err != nil {
		return exportWriteError(path, fmt.Errorf("insert manifest: %w", err))
	}

	for _, alias := range snapshot.Aliases {
		if _, err := conn.ExecContext(ctx, `INSERT INTO aliases(code) VALUES (?)`, alias); err != nil {
			return exportWriteError(path, fmt.Errorf("insert alias %q: %w", alias, err))
		}
	}

	for _, group := range snapshot.Groups {
		if _, err := conn.ExecContext(ctx, `INSERT INTO groups(group_key, name, context) VALUES (?, ?, ?)`,
			group.GroupKey, group.Name, group.Context); err != nil {
			return exportWriteError(path, fmt.Errorf("insert group %q: %w", group.Name, err))
		}
	}

	for _, p := range snapshot.Pellets {
		var completed any
		if p.CompletedAt != nil {
			completed = formatTransferTimestamp(*p.CompletedAt)
		}
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO pellets(
				source_number, group_key, kind, title, description,
				external_id, model, reasoning_effort, status, active_rank,
				review_removed, created_at, updated_at, completed_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			p.SourceNumber,
			nullableInt64Value(p.GroupKey),
			string(p.Kind),
			p.Title,
			p.Description,
			nullableTextValue(p.ExternalID),
			nullableTextValue(p.Model),
			nullableTextValue(p.ReasoningEffort),
			string(p.Status),
			nullableInt64Value(p.ActiveRank),
			boolInt(p.ReviewRemoved),
			formatTransferTimestamp(p.CreatedAt),
			formatTransferTimestamp(p.UpdatedAt),
			completed,
		); err != nil {
			return exportWriteError(path, fmt.Errorf("insert pellet %d: %w", p.SourceNumber, err))
		}
	}

	for _, t := range snapshot.Targets {
		if _, err := conn.ExecContext(ctx, `
			INSERT INTO targets(
				checkpoint_number, ordinal, target_number, target_missing,
				selected_reference, title, description, external_id, group_name
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			t.CheckpointNumber,
			t.Ordinal,
			t.TargetNumber,
			boolInt(t.TargetMissing),
			t.SelectedReference,
			t.Title,
			t.Description,
			nullableTextValue(t.ExternalID),
			nullableTextValue(t.GroupName),
		); err != nil {
			return exportWriteError(path, fmt.Errorf("insert target (%d,%d): %w", t.CheckpointNumber, t.TargetNumber, err))
		}
	}

	if err := verifyForeignKeys(ctx, conn); err != nil {
		return exportWriteError(path, err)
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return exportWriteError(path, fmt.Errorf("commit transfer write: %w", err))
	}
	committed = true

	if err := verifyDatabaseIntegrity(ctx, conn); err != nil {
		return err
	}
	var freelistCount int
	if err := conn.QueryRowContext(ctx, "PRAGMA freelist_count").Scan(&freelistCount); err != nil {
		return exportWriteError(path, fmt.Errorf("read freelist_count: %w", err))
	}
	if freelistCount != 0 {
		return exportWriteError(path, fmt.Errorf("transfer database has %d unused freelist pages", freelistCount))
	}
	var journalMode string
	if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return exportWriteError(path, fmt.Errorf("read journal_mode: %w", err))
	}
	if !strings.EqualFold(journalMode, "delete") {
		return exportWriteError(path, fmt.Errorf("transfer database journal_mode = %q, want delete", journalMode))
	}

	if err := conn.Close(); err != nil {
		return exportWriteError(path, err)
	}
	if err := db.Close(); err != nil {
		return exportWriteError(path, err)
	}
	return nil
}

type transferReadHooks struct {
	afterStage func(stagedPath string) error
}

type stagedTransferFile struct {
	dir    string
	path   string
	digest string
}

func (s stagedTransferFile) cleanup() {
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

// ReadTransferFile stages one private stable snapshot of path while hashing it,
// opens that private snapshot as untrusted data through a separate read-only
// SQLite connection, validates the SQLite header, standalone format, schema
// contract, types, bounds, uniqueness, relationships, and domain invariants,
// and returns the validated TransferSnapshot with its SHA-256 digest.
func ReadTransferFile(ctx context.Context, path string) (storage.TransferSnapshot, error) {
	return readTransferFile(ctx, path, transferReadHooks{})
}

func readTransferFile(ctx context.Context, path string, hooks transferReadHooks) (storage.TransferSnapshot, error) {
	if path == "" {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "transfer file path is empty", nil)
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not resolve transfer file path", err)
	}
	absolutePath = filepath.Clean(absolutePath)

	for _, companion := range transferCompanionPaths(absolutePath) {
		if _, statErr := os.Lstat(companion); statErr == nil {
			return storage.TransferSnapshot{}, invalidTransferFile(
				absolutePath,
				"transfer file must be standalone with no WAL, SHM, or journal companion files",
				nil,
			)
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "could not inspect transfer companion files", statErr)
		}
	}

	stage, err := stageTransferFileSnapshot(absolutePath)
	if err != nil {
		return storage.TransferSnapshot{}, err
	}
	defer stage.cleanup()

	if hooks.afterStage != nil {
		if err := hooks.afterStage(stage.path); err != nil {
			return storage.TransferSnapshot{}, err
		}
	}

	dsn, err := transferReadOnlyDSN(stage.path)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "could not open transfer file", err)
	}
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "could not open transfer file", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	conn, err := db.Conn(ctx)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "could not open transfer file connection", err)
	}
	defer conn.Close()

	if err := verifyTransferReadOnlyRuntime(ctx, conn, absolutePath); err != nil {
		return storage.TransferSnapshot{}, err
	}
	if err := verifyTransferSchemaContract(ctx, conn, absolutePath); err != nil {
		return storage.TransferSnapshot{}, err
	}
	if err := verifyDatabaseIntegrity(ctx, conn); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "transfer SQLite file failed integrity check", err)
	}
	if err := verifyForeignKeys(ctx, conn); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(absolutePath, "transfer file has foreign key violations", err)
	}

	snapshot, err := readTransferTables(ctx, conn, absolutePath)
	if err != nil {
		return storage.TransferSnapshot{}, err
	}
	snapshot.Digest = stage.digest
	if err := ValidateTransferSnapshot(snapshot); err != nil {
		return storage.TransferSnapshot{}, err
	}
	return snapshot, nil
}

func stageTransferFileSnapshot(path string) (stagedTransferFile, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return stagedTransferFile{}, domain.NewError(domain.NotFound, "transfer_file_not_found", "transfer file was not found", map[string]any{"path": path})
		}
		return stagedTransferFile{}, invalidTransferFile(path, "could not open transfer file", err)
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil {
		return stagedTransferFile{}, invalidTransferFile(path, "could not stat transfer file", err)
	}
	if !info.Mode().IsRegular() {
		return stagedTransferFile{}, invalidTransferFile(path, "transfer path is not a regular file", nil)
	}

	var header [100]byte
	n, readErr := io.ReadFull(file, header[:])
	if readErr != nil {
		if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
			return stagedTransferFile{}, invalidTransferFile(path, "file is too small to be a valid SQLite transfer database", readErr)
		}
		return stagedTransferFile{}, invalidTransferFile(path, "could not read transfer file header", readErr)
	}
	if string(header[:len(sqliteHeaderMagic)]) != sqliteHeaderMagic {
		return stagedTransferFile{}, invalidTransferFile(path, "file is not a SQLite 3 database", nil)
	}
	if header[18] == 2 || header[19] == 2 {
		return stagedTransferFile{}, invalidTransferFile(path, "transfer file uses WAL mode; standalone rollback-journal SQLite file is required", nil)
	}
	if header[18] != 1 || header[19] != 1 {
		return stagedTransferFile{}, invalidTransferFile(path, "transfer file uses an unsupported SQLite file format version", nil)
	}

	appID := binary.BigEndian.Uint32(header[68:72])
	userVersion := binary.BigEndian.Uint32(header[60:64])
	if appID != storage.TransferApplicationID {
		if appID == 0 && userVersion > 0 {
			return stagedTransferFile{}, invalidTransferFile(path, "file is not a Pellets transfer snapshot (appears to be a live database or foreign SQLite file)", nil)
		}
		return stagedTransferFile{}, invalidTransferFile(path, "file is not a Pellets transfer snapshot", nil)
	}
	if userVersion != storage.TransferFormatVersion {
		return stagedTransferFile{}, domain.NewError(
			domain.Storage,
			"unsupported_transfer_format_version",
			fmt.Sprintf("transfer format version %d is not supported (supported version: %d)", userVersion, storage.TransferFormatVersion),
			map[string]any{
				"path":              path,
				"file_version":      userVersion,
				"supported_version": storage.TransferFormatVersion,
			},
		)
	}

	tempDir, err := os.MkdirTemp("", "pellets-transfer-read-*")
	if err != nil {
		return stagedTransferFile{}, invalidTransferFile(path, "could not create private transfer snapshot directory", err)
	}
	snapshotPath := filepath.Join(tempDir, "snapshot.sqlite")
	dst, err := os.OpenFile(snapshotPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return stagedTransferFile{}, invalidTransferFile(path, "could not create private transfer snapshot file", err)
	}

	hasher := sha256.New()
	writer := io.MultiWriter(hasher, dst)
	if _, err := writer.Write(header[:n]); err != nil {
		_ = dst.Close()
		_ = os.RemoveAll(tempDir)
		return stagedTransferFile{}, invalidTransferFile(path, "could not stage transfer file header", err)
	}
	if _, err := io.Copy(writer, file); err != nil {
		_ = dst.Close()
		_ = os.RemoveAll(tempDir)
		return stagedTransferFile{}, invalidTransferFile(path, "could not read transfer file contents", err)
	}
	if err := dst.Close(); err != nil {
		_ = os.RemoveAll(tempDir)
		return stagedTransferFile{}, invalidTransferFile(path, "could not finalize private transfer snapshot", err)
	}

	return stagedTransferFile{
		dir:    tempDir,
		path:   snapshotPath,
		digest: hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

func verifyTransferReadOnlyRuntime(ctx context.Context, conn *sql.Conn, path string) error {
	var queryOnly, trustedSchema int
	var appID, userVersion uint32
	if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&queryOnly); err != nil || queryOnly != 1 {
		return invalidTransferFile(path, "transfer connection is not read-only", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA trusted_schema").Scan(&trustedSchema); err != nil || trustedSchema != 0 {
		return invalidTransferFile(path, "transfer connection must disable trusted_schema", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil || appID != storage.TransferApplicationID {
		return invalidTransferFile(path, "transfer application_id mismatch", err)
	}
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&userVersion); err != nil {
		return invalidTransferFile(path, "could not read transfer format version", err)
	}
	if userVersion != storage.TransferFormatVersion {
		return domain.NewError(
			domain.Storage,
			"unsupported_transfer_format_version",
			fmt.Sprintf("transfer format version %d is not supported (supported version: %d)", userVersion, storage.TransferFormatVersion),
			map[string]any{
				"path":              path,
				"file_version":      userVersion,
				"supported_version": storage.TransferFormatVersion,
			},
		)
	}
	return nil
}

func verifyTransferSchemaContract(ctx context.Context, conn *sql.Conn, path string) error {
	transferSchemaContract.Do(buildTransferSchemaContract)
	if transferSchemaContract.err != nil {
		return domain.WrapError(domain.Unexpected, "internal_error", "could not initialize transfer schema contract", nil, transferSchemaContract.err)
	}

	// Reject any trigger, view, or object referencing an unexpected table,
	// including auto-indexes on unknown tables.
	rows, err := conn.QueryContext(ctx, `SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY type, name`)
	if err != nil {
		return invalidTransferFile(path, "could not inspect transfer schema", err)
	}
	defer rows.Close()

	allowedTables := map[string]bool{
		"manifest": true,
		"aliases":  true,
		"groups":   true,
		"pellets":  true,
		"targets":  true,
	}
	var declared []schemaObjectDefinition
	for rows.Next() {
		var objType, name, tblName string
		var sqlText sql.NullString
		if err := rows.Scan(&objType, &name, &tblName, &sqlText); err != nil {
			return invalidTransferFile(path, "could not read transfer schema row", err)
		}
		if objType == "trigger" || objType == "view" {
			return invalidTransferFile(path, fmt.Sprintf("transfer file contains unexpected executable schema object %s %q", objType, name), nil)
		}
		if !allowedTables[tblName] {
			return invalidTransferFile(path, fmt.Sprintf("transfer file contains unexpected schema object %s %q on %q", objType, name, tblName), nil)
		}
		if strings.HasPrefix(name, "sqlite_") {
			if objType != "index" || sqlText.Valid {
				return invalidTransferFile(path, fmt.Sprintf("transfer file contains unexpected internal schema object %s %q", objType, name), nil)
			}
			continue
		}
		if !sqlText.Valid {
			return invalidTransferFile(path, fmt.Sprintf("transfer file contains malformed schema object %s %q", objType, name), nil)
		}
		declared = append(declared, schemaObjectDefinition{
			objectType: objType,
			name:       name,
			tableName:  tblName,
			sql:        sqlText.String,
		})
	}
	if err := rows.Err(); err != nil {
		return invalidTransferFile(path, "could not iterate transfer schema", err)
	}

	want := transferSchemaContract.objects
	if len(declared) != len(want) {
		return invalidTransferFile(path, fmt.Sprintf("transfer schema has %d declared objects, want %d", len(declared), len(want)), nil)
	}
	for i := range want {
		if declared[i].objectType != want[i].objectType ||
			declared[i].name != want[i].name ||
			declared[i].tableName != want[i].tableName ||
			normalizeSchemaSQL(declared[i].sql) != normalizeSchemaSQL(want[i].sql) {
			return invalidTransferFile(path, fmt.Sprintf("transfer schema object %s %q does not match format version %d", declared[i].objectType, declared[i].name, storage.TransferFormatVersion), nil)
		}
	}
	return nil
}

func buildTransferSchemaContract() {
	db, err := sql.Open(driverName, ":memory:")
	if err != nil {
		transferSchemaContract.err = err
		return
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	defer db.Close()

	conn, err := db.Conn(context.Background())
	if err != nil {
		transferSchemaContract.err = err
		return
	}
	defer conn.Close()

	if _, err := conn.ExecContext(context.Background(), transferSchemaSQL); err != nil {
		transferSchemaContract.err = err
		return
	}
	objects, err := readSchemaObjectDefinitions(context.Background(), conn)
	if err != nil {
		transferSchemaContract.err = err
		return
	}
	transferSchemaContract.objects = objects
}

func readTransferTables(ctx context.Context, conn *sql.Conn, path string) (storage.TransferSnapshot, error) {
	var snapshot storage.TransferSnapshot

	// 1. manifest (must have exactly 1 row)
	manifestRows, err := conn.QueryContext(ctx, `
		SELECT singleton, export_uuid, format_version, exported_at, source_code, selection_mode, next_pellet_number,
		       typeof(singleton), typeof(export_uuid), typeof(format_version), typeof(exported_at),
		       typeof(source_code), typeof(selection_mode), typeof(next_pellet_number)
		FROM manifest`)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read manifest table", err)
	}
	manifestCount := 0
	for manifestRows.Next() {
		manifestCount++
		if manifestCount > 1 {
			manifestRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "manifest table must contain exactly one row", nil)
		}
		var singleton int64
		var exportUUID, exportedAtText, sourceCode, selectionMode string
		var formatVersion int
		var nextNumber sql.NullInt64
		var tSingleton, tUUID, tVer, tExpAt, tCode, tMode, tNext string
		if err := manifestRows.Scan(
			&singleton, &exportUUID, &formatVersion, &exportedAtText, &sourceCode, &selectionMode, &nextNumber,
			&tSingleton, &tUUID, &tVer, &tExpAt, &tCode, &tMode, &tNext,
		); err != nil {
			manifestRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "could not scan manifest row", err)
		}
		if singleton != 1 || tSingleton != "integer" || tUUID != "text" || tVer != "integer" ||
			tExpAt != "text" || tCode != "text" || tMode != "text" || (tNext != "null" && tNext != "integer") {
			manifestRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "manifest row has invalid column types", nil)
		}
		exportedAt, parseErr := parseStrictTransferTimestamp("exported_at", exportedAtText)
		if parseErr != nil {
			manifestRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, parseErr.Error(), parseErr)
		}
		var nextPtr *int64
		if nextNumber.Valid {
			v := nextNumber.Int64
			nextPtr = &v
		}
		snapshot.Manifest = storage.TransferManifest{
			ExportUUID:       exportUUID,
			FormatVersion:    formatVersion,
			ExportedAt:       exportedAt,
			SourceCode:       sourceCode,
			SelectionMode:    storage.TransferSelectionMode(selectionMode),
			NextPelletNumber: nextPtr,
		}
	}
	if err := manifestRows.Close(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not close manifest reader", err)
	}
	if err := manifestRows.Err(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read manifest table", err)
	}
	if manifestCount != 1 {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "manifest table must contain exactly one row", nil)
	}

	// 2. aliases
	aliasRows, err := conn.QueryContext(ctx, `SELECT code, typeof(code) FROM aliases ORDER BY code ASC`)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read aliases table", err)
	}
	snapshot.Aliases = make([]string, 0)
	for aliasRows.Next() {
		var code, tCode string
		if err := aliasRows.Scan(&code, &tCode); err != nil {
			aliasRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "could not scan aliases row", err)
		}
		if tCode != "text" {
			aliasRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "alias code must be text", nil)
		}
		snapshot.Aliases = append(snapshot.Aliases, code)
	}
	if err := aliasRows.Close(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not close aliases reader", err)
	}
	if err := aliasRows.Err(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read aliases table", err)
	}

	// 3. groups
	groupRows, err := conn.QueryContext(ctx, `
		SELECT group_key, name, context, typeof(group_key), typeof(name), typeof(context)
		FROM groups
		ORDER BY group_key ASC`)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read groups table", err)
	}
	snapshot.Groups = make([]storage.TransferGroup, 0)
	for groupRows.Next() {
		var g storage.TransferGroup
		var tKey, tName, tCtx string
		if err := groupRows.Scan(&g.GroupKey, &g.Name, &g.Context, &tKey, &tName, &tCtx); err != nil {
			groupRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "could not scan groups row", err)
		}
		if tKey != "integer" || tName != "text" || tCtx != "text" {
			groupRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "groups row has invalid column types", nil)
		}
		snapshot.Groups = append(snapshot.Groups, g)
	}
	if err := groupRows.Close(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not close groups reader", err)
	}
	if err := groupRows.Err(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read groups table", err)
	}

	// 4. pellets
	pelletRows, err := conn.QueryContext(ctx, `
		SELECT source_number, group_key, kind, title, description,
		       external_id, model, reasoning_effort, status, active_rank,
		       review_removed, created_at, updated_at, completed_at,
		       typeof(source_number), typeof(group_key), typeof(kind), typeof(title), typeof(description),
		       typeof(external_id), typeof(model), typeof(reasoning_effort), typeof(status), typeof(active_rank),
		       typeof(review_removed), typeof(created_at), typeof(updated_at), typeof(completed_at)
		FROM pellets
		ORDER BY source_number ASC`)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read pellets table", err)
	}
	snapshot.Pellets = make([]storage.TransferPellet, 0)
	for pelletRows.Next() {
		var p storage.TransferPellet
		var groupKey, activeRank sql.NullInt64
		var kindText, statusText string
		var externalID, model, effort, completedText sql.NullString
		var removedInt int
		var createdText, updatedText string
		var tNum, tGrp, tKind, tTitle, tDesc, tExt, tModel, tEffort, tStatus, tRank, tRem, tCreated, tUpdated, tCompleted string
		if err := pelletRows.Scan(
			&p.SourceNumber, &groupKey, &kindText, &p.Title, &p.Description,
			&externalID, &model, &effort, &statusText, &activeRank,
			&removedInt, &createdText, &updatedText, &completedText,
			&tNum, &tGrp, &tKind, &tTitle, &tDesc,
			&tExt, &tModel, &tEffort, &tStatus, &tRank,
			&tRem, &tCreated, &tUpdated, &tCompleted,
		); err != nil {
			pelletRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "could not scan pellets row", err)
		}
		if tNum != "integer" || (tGrp != "null" && tGrp != "integer") ||
			tKind != "text" || tTitle != "text" || tDesc != "text" ||
			(tExt != "null" && tExt != "text") || (tModel != "null" && tModel != "text") || (tEffort != "null" && tEffort != "text") ||
			tStatus != "text" || (tRank != "null" && tRank != "integer") ||
			tRem != "integer" || tCreated != "text" || tUpdated != "text" ||
			(tCompleted != "null" && tCompleted != "text") {
			pelletRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "pellets row has invalid column types", nil)
		}
		if removedInt != 0 && removedInt != 1 {
			pelletRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "review_removed must be 0 or 1", nil)
		}
		if groupKey.Valid {
			v := groupKey.Int64
			p.GroupKey = &v
		}
		p.Kind = domain.PelletKind(kindText)
		p.ExternalID = nullableTextPointer(externalID)
		p.Model = nullableTextPointer(model)
		p.ReasoningEffort = nullableTextPointer(effort)
		p.Status = domain.PelletStatus(statusText)
		if activeRank.Valid {
			v := activeRank.Int64
			p.ActiveRank = &v
		}
		p.ReviewRemoved = removedInt == 1

		var parseErr error
		if p.CreatedAt, parseErr = parseStrictTransferTimestamp("created_at", createdText); parseErr != nil {
			pelletRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, parseErr.Error(), parseErr)
		}
		if p.UpdatedAt, parseErr = parseStrictTransferTimestamp("updated_at", updatedText); parseErr != nil {
			pelletRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, parseErr.Error(), parseErr)
		}
		if completedText.Valid {
			completedAt, compErr := parseStrictTransferTimestamp("completed_at", completedText.String)
			if compErr != nil {
				pelletRows.Close()
				return storage.TransferSnapshot{}, invalidTransferFile(path, compErr.Error(), compErr)
			}
			p.CompletedAt = &completedAt
		}
		snapshot.Pellets = append(snapshot.Pellets, p)
	}
	if err := pelletRows.Close(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not close pellets reader", err)
	}
	if err := pelletRows.Err(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read pellets table", err)
	}

	// 5. targets
	targetRows, err := conn.QueryContext(ctx, `
		SELECT checkpoint_number, ordinal, target_number, target_missing,
		       selected_reference, title, description, external_id, group_name,
		       typeof(checkpoint_number), typeof(ordinal), typeof(target_number), typeof(target_missing),
		       typeof(selected_reference), typeof(title), typeof(description), typeof(external_id), typeof(group_name)
		FROM targets
		ORDER BY checkpoint_number ASC, ordinal ASC`)
	if err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read targets table", err)
	}
	snapshot.Targets = make([]storage.TransferTarget, 0)
	for targetRows.Next() {
		var t storage.TransferTarget
		var missingInt int
		var externalID, groupName sql.NullString
		var tCP, tOrd, tNum, tMiss, tRef, tTitle, tDesc, tExt, tGrp string
		if err := targetRows.Scan(
			&t.CheckpointNumber, &t.Ordinal, &t.TargetNumber, &missingInt,
			&t.SelectedReference, &t.Title, &t.Description, &externalID, &groupName,
			&tCP, &tOrd, &tNum, &tMiss, &tRef, &tTitle, &tDesc, &tExt, &tGrp,
		); err != nil {
			targetRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "could not scan targets row", err)
		}
		if tCP != "integer" || tOrd != "integer" || tNum != "integer" || tMiss != "integer" ||
			tRef != "text" || tTitle != "text" || tDesc != "text" ||
			(tExt != "null" && tExt != "text") || (tGrp != "null" && tGrp != "text") {
			targetRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "targets row has invalid column types", nil)
		}
		if missingInt != 0 && missingInt != 1 {
			targetRows.Close()
			return storage.TransferSnapshot{}, invalidTransferFile(path, "target_missing must be 0 or 1", nil)
		}
		t.TargetMissing = missingInt == 1
		t.ExternalID = nullableTextPointer(externalID)
		t.GroupName = nullableTextPointer(groupName)
		snapshot.Targets = append(snapshot.Targets, t)
	}
	if err := targetRows.Close(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not close targets reader", err)
	}
	if err := targetRows.Err(); err != nil {
		return storage.TransferSnapshot{}, invalidTransferFile(path, "could not read targets table", err)
	}

	return snapshot, nil
}

// ValidateTransferSnapshot validates every structural, relational, and domain
// invariant of a TransferSnapshot independent of SQLite CHECK constraints.
func ValidateTransferSnapshot(snapshot storage.TransferSnapshot) error {
	m := snapshot.Manifest
	if !storage.IsCanonicalTransferUUID(m.ExportUUID) {
		return invalidTransferData("manifest.export_uuid must be a canonical lowercase UUID")
	}
	if m.FormatVersion != storage.TransferFormatVersion {
		return domain.NewError(
			domain.Storage,
			"unsupported_transfer_format_version",
			fmt.Sprintf("transfer format version %d is not supported (supported version: %d)", m.FormatVersion, storage.TransferFormatVersion),
			map[string]any{"file_version": m.FormatVersion, "supported_version": storage.TransferFormatVersion},
		)
	}
	if m.ExportedAt.IsZero() {
		return invalidTransferData("manifest.exported_at is required")
	}
	if err := domain.ValidateProjectCode(m.SourceCode); err != nil {
		return invalidTransferData("manifest.source_code is invalid")
	}
	switch m.SelectionMode {
	case storage.TransferSelectionAll:
		if m.NextPelletNumber == nil || *m.NextPelletNumber <= 0 {
			return invalidTransferData("manifest.next_pellet_number must be positive for whole-project exports")
		}
	case storage.TransferSelectionPartial:
		if m.NextPelletNumber != nil {
			return invalidTransferData("manifest.next_pellet_number must be null for partial exports")
		}
	default:
		return invalidTransferData(fmt.Sprintf("manifest.selection_mode %q is invalid", m.SelectionMode))
	}

	seenAliases := make(map[string]bool, len(snapshot.Aliases))
	for _, alias := range snapshot.Aliases {
		if err := domain.ValidateProjectCode(alias); err != nil {
			return invalidTransferData(fmt.Sprintf("alias %q is not a valid project code", alias))
		}
		if alias == m.SourceCode {
			return invalidTransferData(fmt.Sprintf("alias %q duplicates manifest.source_code", alias))
		}
		if seenAliases[alias] {
			return invalidTransferData(fmt.Sprintf("duplicate alias %q", alias))
		}
		seenAliases[alias] = true
	}

	groupsByKey := make(map[int64]storage.TransferGroup, len(snapshot.Groups))
	seenGroupNames := make(map[string]bool, len(snapshot.Groups))
	for _, g := range snapshot.Groups {
		if g.GroupKey <= 0 {
			return invalidTransferData("group_key must be positive")
		}
		if _, dup := groupsByKey[g.GroupKey]; dup {
			return invalidTransferData(fmt.Sprintf("duplicate group_key %d", g.GroupKey))
		}
		if err := storage.ValidateGroupName(g.Name); err != nil {
			return invalidTransferData(fmt.Sprintf("group %d has invalid name", g.GroupKey))
		}
		if seenGroupNames[g.Name] {
			return invalidTransferData(fmt.Sprintf("duplicate group name %q", g.Name))
		}
		if err := storage.ValidateGroupContext(g.Context); err != nil {
			return invalidTransferData(fmt.Sprintf("group %q has invalid or oversized context", g.Name))
		}
		groupsByKey[g.GroupKey] = g
		seenGroupNames[g.Name] = true
	}

	pelletsByNumber := make(map[int64]storage.TransferPellet, len(snapshot.Pellets))
	activeRanks := make(map[int64]bool)
	for _, p := range snapshot.Pellets {
		if p.SourceNumber <= 0 {
			return invalidTransferData("pellet source_number must be positive")
		}
		if _, dup := pelletsByNumber[p.SourceNumber]; dup {
			return invalidTransferData(fmt.Sprintf("duplicate pellet source_number %d", p.SourceNumber))
		}
		if m.SelectionMode == storage.TransferSelectionAll && p.SourceNumber >= *m.NextPelletNumber {
			return invalidTransferData(fmt.Sprintf("pellet source_number %d must be less than manifest.next_pellet_number %d", p.SourceNumber, *m.NextPelletNumber))
		}
		if p.GroupKey != nil {
			if _, ok := groupsByKey[*p.GroupKey]; !ok {
				return invalidTransferData(fmt.Sprintf("pellet %d references unknown group_key %d", p.SourceNumber, *p.GroupKey))
			}
		}
		if p.Kind != domain.PelletOrdinary && p.Kind != domain.PelletReviewCheckpoint {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid kind %q", p.SourceNumber, p.Kind))
		}
		if !utf8.ValidString(p.Title) || strings.TrimSpace(p.Title) == "" {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid title", p.SourceNumber))
		}
		if !utf8.ValidString(p.Description) {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid UTF-8 description", p.SourceNumber))
		}
		if p.ExternalID != nil && (*p.ExternalID == "" || !utf8.ValidString(*p.ExternalID)) {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid external_id", p.SourceNumber))
		}
		if err := storage.ValidatePelletPreferences(p.Model, p.ReasoningEffort); err != nil {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid model or reasoning_effort", p.SourceNumber))
		}
		if err := domain.ValidatePelletStatus(p.Status); err != nil {
			return invalidTransferData(fmt.Sprintf("pellet %d has invalid status %q", p.SourceNumber, p.Status))
		}
		if p.Status == domain.PelletOpen || p.Status == domain.PelletInProgress {
			if p.ActiveRank == nil || *p.ActiveRank <= 0 {
				return invalidTransferData(fmt.Sprintf("active pellet %d must have a positive active_rank", p.SourceNumber))
			}
			if activeRanks[*p.ActiveRank] {
				return invalidTransferData(fmt.Sprintf("duplicate active_rank %d", *p.ActiveRank))
			}
			activeRanks[*p.ActiveRank] = true
		} else if p.ActiveRank != nil {
			return invalidTransferData(fmt.Sprintf("inactive pellet %d must not have active_rank", p.SourceNumber))
		}
		if p.ReviewRemoved && (p.Kind != domain.PelletReviewCheckpoint || p.Status != domain.PelletMaybeLater) {
			return invalidTransferData(fmt.Sprintf("pellet %d cannot have review_removed set for kind=%q status=%q", p.SourceNumber, p.Kind, p.Status))
		}
		if p.CreatedAt.IsZero() || p.UpdatedAt.IsZero() {
			return invalidTransferData(fmt.Sprintf("pellet %d requires created_at and updated_at", p.SourceNumber))
		}
		if p.UpdatedAt.Before(p.CreatedAt) {
			return invalidTransferData(fmt.Sprintf("pellet %d has updated_at before created_at", p.SourceNumber))
		}
		if p.Status == domain.PelletClosed {
			if p.CompletedAt == nil || p.CompletedAt.IsZero() {
				return invalidTransferData(fmt.Sprintf("closed pellet %d requires completed_at", p.SourceNumber))
			}
			if p.CompletedAt.Before(p.CreatedAt) {
				return invalidTransferData(fmt.Sprintf("closed pellet %d has completed_at before created_at", p.SourceNumber))
			}
		} else if p.CompletedAt != nil {
			return invalidTransferData(fmt.Sprintf("non-closed pellet %d must not have completed_at", p.SourceNumber))
		}
		pelletsByNumber[p.SourceNumber] = p
	}

	// Active ranks must form a contiguous 1..K sequence.
	for rank := int64(1); rank <= int64(len(activeRanks)); rank++ {
		if !activeRanks[rank] {
			return invalidTransferData(fmt.Sprintf("active_rank values must be contiguous 1..%d (missing %d)", len(activeRanks), rank))
		}
	}

	targetsByCP := make(map[int64][]storage.TransferTarget)
	seenCPTarget := make(map[[2]int64]bool)
	for _, t := range snapshot.Targets {
		cp, ok := pelletsByNumber[t.CheckpointNumber]
		if !ok {
			return invalidTransferData(fmt.Sprintf("target references unknown checkpoint %d", t.CheckpointNumber))
		}
		if cp.Kind != domain.PelletReviewCheckpoint {
			return invalidTransferData(fmt.Sprintf("target owner %d is not a review_checkpoint", t.CheckpointNumber))
		}
		if t.Ordinal < 0 {
			return invalidTransferData(fmt.Sprintf("target ordinal for checkpoint %d must be non-negative", t.CheckpointNumber))
		}
		if t.TargetNumber <= 0 || t.TargetNumber == t.CheckpointNumber {
			return invalidTransferData(fmt.Sprintf("invalid target_number %d for checkpoint %d", t.TargetNumber, t.CheckpointNumber))
		}
		if m.SelectionMode == storage.TransferSelectionAll && t.TargetNumber >= *m.NextPelletNumber {
			return invalidTransferData(fmt.Sprintf("target_number %d must be less than manifest.next_pellet_number %d", t.TargetNumber, *m.NextPelletNumber))
		}
		pair := [2]int64{t.CheckpointNumber, t.TargetNumber}
		if seenCPTarget[pair] {
			return invalidTransferData(fmt.Sprintf("duplicate target %d for checkpoint %d", t.TargetNumber, t.CheckpointNumber))
		}
		seenCPTarget[pair] = true

		if targetPellet, exists := pelletsByNumber[t.TargetNumber]; t.TargetMissing {
			if exists {
				return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d is marked missing but exists in pellets", t.TargetNumber, t.CheckpointNumber))
			}
		} else {
			if !exists {
				return invalidTransferData(fmt.Sprintf("surviving target %d for checkpoint %d is absent from pellets", t.TargetNumber, t.CheckpointNumber))
			}
			if targetPellet.Kind != domain.PelletOrdinary {
				return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d must be an ordinary pellet", t.TargetNumber, t.CheckpointNumber))
			}
		}

		parsedRef, err := domain.ParsePelletReference(t.SelectedReference)
		if err != nil || parsedRef.Number != t.TargetNumber {
			return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d has invalid selected_reference %q", t.TargetNumber, t.CheckpointNumber, t.SelectedReference))
		}
		if !utf8.ValidString(t.Title) || strings.TrimSpace(t.Title) == "" {
			return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d has invalid title", t.TargetNumber, t.CheckpointNumber))
		}
		if !utf8.ValidString(t.Description) {
			return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d has invalid UTF-8 description", t.TargetNumber, t.CheckpointNumber))
		}
		if t.ExternalID != nil && (*t.ExternalID == "" || !utf8.ValidString(*t.ExternalID)) {
			return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d has invalid external_id", t.TargetNumber, t.CheckpointNumber))
		}
		if t.GroupName != nil {
			if err := storage.ValidateGroupName(*t.GroupName); err != nil {
				return invalidTransferData(fmt.Sprintf("target %d for checkpoint %d has invalid group_name", t.TargetNumber, t.CheckpointNumber))
			}
		}
		targetsByCP[t.CheckpointNumber] = append(targetsByCP[t.CheckpointNumber], t)
	}

	for _, p := range snapshot.Pellets {
		if p.Kind != domain.PelletReviewCheckpoint {
			continue
		}
		cpTargets := targetsByCP[p.SourceNumber]
		if len(cpTargets) == 0 || len(cpTargets) > 1000 {
			return invalidTransferData(fmt.Sprintf("review checkpoint %d must have between 1 and 1000 targets (got %d)", p.SourceNumber, len(cpTargets)))
		}
		seenOrdinals := make(map[int64]bool, len(cpTargets))
		for _, t := range cpTargets {
			if seenOrdinals[t.Ordinal] {
				return invalidTransferData(fmt.Sprintf("duplicate ordinal %d for checkpoint %d", t.Ordinal, p.SourceNumber))
			}
			seenOrdinals[t.Ordinal] = true
		}
		for ord := int64(0); ord < int64(len(cpTargets)); ord++ {
			if !seenOrdinals[ord] {
				return invalidTransferData(fmt.Sprintf("checkpoint %d target ordinals must be contiguous 0..%d (missing %d)", p.SourceNumber, len(cpTargets)-1, ord))
			}
		}
	}

	return nil
}

func transferWriteDSN(path string) (string, error) {
	u, err := absoluteFileURL(path)
	if err != nil {
		return "", err
	}
	query := u.Query()
	query.Add("_pragma", "foreign_keys(ON)")
	query.Add("_pragma", "synchronous(FULL)")
	query.Add("_pragma", "trusted_schema(OFF)")
	query.Add("_pragma", "journal_mode(DELETE)")
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func transferReadOnlyDSN(path string) (string, error) {
	u, err := absoluteFileURL(path)
	if err != nil {
		return "", err
	}
	query := u.Query()
	query.Set("mode", "ro")
	query.Set("immutable", "1")
	query.Add("_pragma", "query_only(ON)")
	query.Add("_pragma", "trusted_schema(OFF)")
	query.Add("_pragma", "foreign_keys(ON)")
	u.RawQuery = query.Encode()
	return u.String(), nil
}

func formatTransferTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func parseStrictTransferTimestamp(label, value string) (time.Time, error) {
	if !strings.HasSuffix(value, "Z") {
		return time.Time{}, fmt.Errorf("%s %q must be a UTC RFC 3339 timestamp ending in Z", label, value)
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse %s %q: %w", label, value, err)
	}
	return parsed.UTC(), nil
}

func transferCompanionPaths(path string) []string {
	return []string{
		path + "-wal",
		path + "-shm",
		path + "-journal",
	}
}

func cleanupTransferFiles(path string) {
	for _, companion := range transferCompanionPaths(path) {
		_ = os.Remove(companion)
	}
	_ = os.Remove(path)
}

func syncFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	return errors.Join(syncErr, closeErr)
}

func exportPathExistsError(path string) error {
	return domain.NewError(
		domain.Conflict,
		"export_path_exists",
		"export destination already exists",
		map[string]any{"path": path},
	)
}

func exportWriteError(path string, err error) error {
	return domain.WrapError(
		domain.Storage,
		"export_write_failed",
		"could not write the export file",
		map[string]any{"path": path},
		err,
	)
}

func exportStorageError(action string, err error) error {
	if stable := stableDatabaseError(action, err); stable != nil {
		return stable
	}
	return domain.WrapError(
		domain.Storage,
		"export_storage_failed",
		"could not read export data from the database",
		nil,
		fmt.Errorf("%s: %w", action, err),
	)
}

func invalidTransferFile(path, message string, cause error) error {
	details := map[string]any{}
	if path != "" {
		details["path"] = path
	}
	return domain.WrapError(domain.Storage, "invalid_transfer_file", message, details, cause)
}

func invalidTransferData(message string) error {
	return domain.NewError(domain.Storage, "invalid_transfer_file", message, nil)
}
