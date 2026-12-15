package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"unicode"
)

type schemaObjectDefinition struct {
	objectType string
	name       string
	tableName  string
	sql        string
}

var productionSchemaContracts struct {
	sync.Once
	byVersion map[int][]schemaObjectDefinition
	err       error
}

// verifyProductionSchemaContract compares every persistent declared object
// with the endpoint produced by the immutable migrations. Building the
// reference in an in-memory database keeps the preflight independent of
// formatting while the database being opened remains read-only.
func verifyProductionSchemaContract(ctx context.Context, conn *sql.Conn, version int) error {
	productionSchemaContracts.Do(buildProductionSchemaContracts)
	if productionSchemaContracts.err != nil {
		return productionSchemaContracts.err
	}

	want, ok := productionSchemaContracts.byVersion[version]
	if !ok {
		return fmt.Errorf("no production schema contract for version %d", version)
	}
	got, err := readSchemaObjectDefinitions(ctx, conn)
	if err != nil {
		return fmt.Errorf("read schema objects: %w", err)
	}
	if len(got) != len(want) {
		return fmt.Errorf("schema has %d declared objects, want %d", len(got), len(want))
	}
	for index := range want {
		if got[index].objectType != want[index].objectType ||
			got[index].name != want[index].name ||
			got[index].tableName != want[index].tableName {
			return fmt.Errorf(
				"schema object %d is %s %q on %q, want %s %q on %q",
				index,
				got[index].objectType,
				got[index].name,
				got[index].tableName,
				want[index].objectType,
				want[index].name,
				want[index].tableName,
			)
		}
		if normalizeSchemaSQL(got[index].sql) != normalizeSchemaSQL(want[index].sql) {
			return fmt.Errorf("schema definition for %s %q does not match version %d", want[index].objectType, want[index].name, version)
		}
	}
	return nil
}

func buildProductionSchemaContracts() {
	database, err := sql.Open(driverName, ":memory:")
	if err != nil {
		productionSchemaContracts.err = fmt.Errorf("open in-memory schema contract database: %w", err)
		return
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	defer database.Close()

	conn, err := database.Conn(context.Background())
	if err != nil {
		productionSchemaContracts.err = fmt.Errorf("open in-memory schema contract connection: %w", err)
		return
	}
	defer conn.Close()

	endpoints := []struct {
		version int
		name    string
		sql     string
	}{
		{version: 1, name: "initial", sql: migration1SQL},
		{version: 2, name: "database-identity", sql: migration2SQL},
		{version: 3, name: "project-workspaces", sql: migration3SQL},
		{version: 4, name: "project-code-redirects", sql: migration4SQL},
		{version: 5, name: "pellet-add-requests", sql: migration5SQL},
		{version: 6, name: "workspace-run-settings", sql: migration6SQL},
		{version: 7, name: "execution-runs", sql: migration7SQL},
		{version: 8, name: "execution-prompt-prefix", sql: migration8SQL},
		{version: 9, name: "execution-finalization", sql: migration9SQL},
		{version: 10, name: "execution-interactions", sql: migration10SQL},
		{version: 11, name: "execution-recovery", sql: migration11SQL},
		{version: 12, name: "review-checkpoints", sql: migration12SQL},
		{version: 13, name: "review-execution", sql: migration13SQL},
		{version: 14, name: "checkpoint-triage", sql: migration14SQL},
		{version: 15, name: "no-change-completion", sql: migration15SQL},
		{version: 16, name: "workspace-group-assignments", sql: migration16SQL},
		{version: 17, name: "checkpoint-management", sql: migration17SQL},
		{version: 18, name: "live-implementation-changes", sql: migration18SQL},
		{version: 19, name: "planning-chats", sql: migration19SQL},
		{version: 20, name: "settings", sql: migration20SQL},
		{version: 21, name: "project-groups", sql: migration21SQL},
		{version: 22, name: "execution-group-context", sql: migration22SQL},
		{version: 23, name: "checkpoint-context-digest", sql: migration23SQL},
		{version: 24, name: "model-catalog", sql: migration24SQL},
		{version: 25, name: "pellet-execution-preferences", sql: migration25SQL},
		{version: 26, name: "review-completed-implementations", sql: migration26SQL},
		{version: 27, name: "workspace-pruning", sql: migration27SQL},
		{version: 28, name: "remove-server-execution", sql: migration28SQL},
		{version: 29, name: "transfer-imports", sql: migration29SQL},
	}
	productionSchemaContracts.byVersion = make(map[int][]schemaObjectDefinition, len(endpoints))
	for _, endpoint := range endpoints {
		if _, err := conn.ExecContext(context.Background(), endpoint.sql); err != nil {
			productionSchemaContracts.err = fmt.Errorf("build schema contract for migration %d (%s): %w", endpoint.version, endpoint.name, err)
			return
		}
		definitions, err := readSchemaObjectDefinitions(context.Background(), conn)
		if err != nil {
			productionSchemaContracts.err = fmt.Errorf("read schema contract for migration %d (%s): %w", endpoint.version, endpoint.name, err)
			return
		}
		productionSchemaContracts.byVersion[endpoint.version] = definitions
	}
}

func readSchemaObjectDefinitions(ctx context.Context, conn *sql.Conn) ([]schemaObjectDefinition, error) {
	rows, err := conn.QueryContext(ctx, `
		SELECT type, name, tbl_name, sql
		FROM sqlite_schema
		WHERE name NOT GLOB 'sqlite_*'
		  AND sql IS NOT NULL
		ORDER BY type, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var definitions []schemaObjectDefinition
	for rows.Next() {
		var definition schemaObjectDefinition
		if err := rows.Scan(&definition.objectType, &definition.name, &definition.tableName, &definition.sql); err != nil {
			return nil, err
		}
		definitions = append(definitions, definition)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return definitions, nil
}

// normalizeSchemaSQL collapses insignificant whitespace outside quoted SQL
// values and identifiers. Whitespace within quotes remains part of the schema
// contract (notably for FTS tokenizer configuration).
func normalizeSchemaSQL(statement string) string {
	var normalized strings.Builder
	normalized.Grow(len(statement))
	pendingSpace := false
	var quote rune
	for _, current := range statement {
		if quote != 0 {
			normalized.WriteRune(current)
			if quote == '[' {
				if current == ']' {
					quote = 0
				}
			} else if current == quote {
				quote = 0
			}
			continue
		}
		if unicode.IsSpace(current) {
			pendingSpace = normalized.Len() > 0
			continue
		}
		if pendingSpace {
			normalized.WriteByte(' ')
			pendingSpace = false
		}
		switch current {
		case '\'', '"', '`', '[':
			quote = current
		}
		normalized.WriteRune(current)
	}
	return normalized.String()
}
