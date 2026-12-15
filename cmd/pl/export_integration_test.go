package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pellets/internal/storage/sqlite"
)

func TestCompiledExportEndToEndIsolationAndAtomicPublication(t *testing.T) {
	executable := buildFoundationExecutable(t)

	common := filepath.Join(t.TempDir(), "common")
	apiRepo := filepath.Join(common, "api")
	otherRepo := filepath.Join(common, "other")
	for _, dir := range []string{apiRepo, otherRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := foundationGitCommand(dir, "init", "-q"); err != nil {
			t.Fatalf("git init %s: %v\n%s", dir, err, out)
		}
	}

	// Verify help output advertises export.
	help := runFoundationCLI(t, executable, common, "--help")
	if help.exit != 0 || !strings.Contains(help.stdout, "export       Export projects, groups, and pellets") {
		t.Fatalf("export missing from help: %+v", help)
	}

	// Initialize shared parent database per AGENTS.md isolation rules.
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, common, "init-db"), "init-db")

	// Register and populate api (renamed from svc -> api).
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "project", "rename", "svc"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "project", "rename", "api"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "group", "create", "parser", "--context", "# Parser\nSee svc-99.\n"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "group", "create", "private-g", "--context", "PRIVATE_GROUP_INSTRUCTIONS"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "group", "create", "empty-g"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "memory", "add", "--text", "SENTINEL_API_MEMORY", "--created-by", "human"), "memory add")

	p1 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "add", "Parser task", "--group", "parser"))
	p2 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "add", "Private target", "--group", "private-g"))
	_ = decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "add", "Private sibling", "--group", "private-g"))
	cp := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "add", "Review parser", "--review-targets", p1+","+p2))
	pHigh := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "add", "Highest to purge"))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "close", pHigh), "close")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "purge", "--project", "api", "--yes"), "purge")

	// Register and populate unrelated other repo in the same database.
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, otherRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, otherRepo, "group", "create", "OTHER_GROUP", "--context", "SENTINEL_OTHER_CTX"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, otherRepo, "add", "SENTINEL_OTHER_TASK", "--group", "OTHER_GROUP"), "add")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, otherRepo, "memory", "add", "--text", "SENTINEL_OTHER_MEM", "--created-by", "human"), "memory add")

	// 1. Dry-run with omitted target reports omitted_targets and creates no file.
	dryOut := filepath.Join(common, "dry.sqlite")
	dryRes := runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "export", dryOut, "--group", "parser", "--pellet", cp, "--dry-run")
	if dryRes.exit != 0 || !strings.Contains(dryRes.stdout, `"omitted_targets":[{"target":"`+p2+`"`) {
		t.Fatalf("dry-run omitted target unexpected: %+v", dryRes)
	}
	if _, err := os.Stat(dryOut); !os.IsNotExist(err) {
		t.Fatalf("dry-run created file: %v", err)
	}

	// 2. Real export without --include-targets fails with exit 4 and creates no file.
	failOut := filepath.Join(common, "fail.sqlite")
	failRes := runFoundationCLIWithBlockedStdin(t, executable, apiRepo, "export", failOut, "--group", "parser", "--pellet", cp)
	if failRes.exit != 4 || !strings.Contains(failRes.stderr, `"code":"omitted_review_targets"`) {
		t.Fatalf("expected omitted_review_targets failure: %+v", failRes)
	}
	if _, err := os.Stat(failOut); !os.IsNotExist(err) {
		t.Fatalf("failed export created file: %v", err)
	}

	// 3. Partial export with overlapping selectors (alias spelling + group + checkpoint + --include-targets).
	partialOut := filepath.Join(common, "partial.sqlite")
	aliasP1 := strings.Replace(p1, "api-", "svc-", 1)
	partialRes := runFoundationCLIWithBlockedStdin(t, executable, apiRepo,
		"export", partialOut, "--group", "parser", "--pellet", aliasP1, "--pellet", cp, "--include-targets")
	mustFoundationSuccess(t, partialRes, "export")
	if !strings.Contains(partialRes.stdout, `"added_targets":["`+p2+`"]`) ||
		!strings.Contains(partialRes.stdout, `"group":"private-g"`) ||
		!strings.Contains(partialRes.stdout, `"reference":"api-99"`) {
		t.Fatalf("partial export summary unexpected: %s", partialRes.stdout)
	}

	snap, err := sqlite.ReadTransferFile(context.Background(), partialOut)
	if err != nil {
		t.Fatalf("ReadTransferFile(partial): %v", err)
	}
	if snap.Manifest.SourceCode != "api" || len(snap.Pellets) != 3 || len(snap.Groups) != 2 {
		t.Fatalf("partial snapshot = %+v", snap)
	}

	// Verify zero unrelated bytes leaked into partial.sqlite and zero companion files exist.
	rawBytes, err := os.ReadFile(partialOut)
	if err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{"SENTINEL_API_MEMORY", "SENTINEL_OTHER_CTX", "SENTINEL_OTHER_TASK", "SENTINEL_OTHER_MEM", "Private sibling"} {
		if bytes.Contains(rawBytes, []byte(sentinel)) {
			t.Fatalf("partial export leaked sentinel %q", sentinel)
		}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(partialOut + suffix); !os.IsNotExist(err) {
			t.Fatalf("unexpected companion file %s: %v", partialOut+suffix, err)
		}
	}

	// 4. Re-exporting to existing file fails with exit 4 and keeps original bytes intact.
	overwrite := runFoundationCLIWithBlockedStdin(t, executable, common, "--project", "svc", "export", partialOut, "--all")
	if overwrite.exit != 4 || !strings.Contains(overwrite.stderr, `"code":"export_path_exists"`) {
		t.Fatalf("overwrite attempt = %+v", overwrite)
	}
	afterBytes, err := os.ReadFile(partialOut)
	if err != nil || !bytes.Equal(rawBytes, afterBytes) {
		t.Fatalf("existing export file changed after failed overwrite: %v", err)
	}

	// 5. Whole-project export from common parent using redirected --project svc preserves next_pellet_number and empty group.
	wholeOut := filepath.Join(common, "whole.sqlite")
	wholeRes := runFoundationCLIWithBlockedStdin(t, executable, common, "--project", "svc", "export", wholeOut, "--all")
	mustFoundationSuccess(t, wholeRes, "export")
	wholeSnap, err := sqlite.ReadTransferFile(context.Background(), wholeOut)
	if err != nil {
		t.Fatalf("ReadTransferFile(whole): %v", err)
	}
	if wholeSnap.Manifest.NextPelletNumber == nil || *wholeSnap.Manifest.NextPelletNumber != 6 {
		t.Fatalf("next_pellet_number = %v, want 6 (after purged #5)", wholeSnap.Manifest.NextPelletNumber)
	}
	if len(wholeSnap.Groups) != 3 || len(wholeSnap.Pellets) != 4 {
		t.Fatalf("whole snapshot counts: groups=%d pellets=%d", len(wholeSnap.Groups), len(wholeSnap.Pellets))
	}
}

func TestCompiledExportRejectsOlderSchemaWithoutMigrating(t *testing.T) {
	executable := buildFoundationExecutable(t)

	repoDir := filepath.Join(t.TempDir(), "legacy-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".pellets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := foundationGitCommand(repoDir, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	fixtureBytes, err := os.ReadFile(filepath.Join("..", "..", "internal", "storage", "sqlite", "testdata", "released-v26.db"))
	if err != nil {
		t.Fatalf("read released-v26.db fixture: %v", err)
	}
	dbPath := filepath.Join(repoDir, ".pellets", "pellets.db")
	if err := os.WriteFile(dbPath, fixtureBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	outFile := filepath.Join(repoDir, "should-not-exist.sqlite")
	for _, args := range [][]string{
		{"--project", "demo", "export", outFile, "--all", "--dry-run"},
		{"--project", "demo", "export", outFile, "--all"},
	} {
		res := runFoundationCLIWithBlockedStdin(t, executable, repoDir, args...)
		if res.exit == 0 || !strings.Contains(res.stderr, `"code":"schema_version_unsupported"`) {
			t.Fatalf("pl %v = %+v, want schema_version_unsupported error", args, res)
		}
		if _, statErr := os.Lstat(outFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pl %v created output file: %v", args, statErr)
		}
		afterBytes, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterBytes, fixtureBytes) {
			t.Fatalf("pl %v mutated legacy database bytes", args)
		}
		if _, statErr := os.Lstat(dbPath + "-journal"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pl %v created unexpected journal %q: %v", args, dbPath+"-journal", statErr)
		}
		// released-v26.db uses WAL mode; mode=ro in a writable directory may
		// create an empty 0-byte -wal (and -shm) for WAL visibility without
		// writing any WAL frames.
		if info, statErr := os.Lstat(dbPath + "-wal"); statErr == nil && info.Size() != 0 {
			t.Fatalf("pl %v wrote %d bytes to WAL sidecar %q", args, info.Size(), dbPath+"-wal")
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("stat WAL sidecar %q: %v", dbPath+"-wal", statErr)
		}
	}

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var version int
	if err := raw.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 26 {
		t.Fatalf("legacy database user_version = %d, want 26 (unmigrated)", version)
	}
}

func TestCompiledExportRejectsHotJournalWithoutRecovery(t *testing.T) {
	executable := buildFoundationExecutable(t)

	repoDir := filepath.Join(t.TempDir(), "hot-journal-repo")
	if err := os.MkdirAll(filepath.Join(repoDir, ".pellets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := foundationGitCommand(repoDir, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}

	// Build a rollback-mode older database with an authentic hot journal from
	// an uncommitted transaction that spilled dirty pages to disk.
	stageDir := t.TempDir()
	livePath := filepath.Join(stageDir, "live-rollback.db")
	raw, err := sql.Open("sqlite", livePath)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetMaxOpenConns(1)
	raw.SetMaxIdleConns(1)
	defer raw.Close()
	for _, stmt := range []string{
		"PRAGMA journal_mode = DELETE",
		"PRAGMA synchronous = OFF",
		"PRAGMA page_size = 4096",
		"PRAGMA user_version = 26",
		"CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)",
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	initialBody := strings.Repeat("x", 3000)
	for i := 1; i <= 5; i++ {
		if _, err := raw.Exec("INSERT INTO notes (id, body) VALUES (?, ?)", i, initialBody); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	cleanDB, err := os.ReadFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	dirtyBody := strings.Repeat("y", 3000)
	for i := 1; i <= 5; i++ {
		if _, err := tx.Exec("UPDATE notes SET body = ? WHERE id = ?", dirtyBody, i); err != nil {
			_ = tx.Rollback()
			t.Fatalf("update %d: %v", i, err)
		}
	}
	beforeJournal, err := os.ReadFile(livePath + "-journal")
	if err != nil || len(beforeJournal) == 0 {
		_ = tx.Rollback()
		t.Fatalf("expected non-empty hot journal, len=%d err=%v", len(beforeJournal), err)
	}
	hotJournalMagic := []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
	if !bytes.HasPrefix(beforeJournal, hotJournalMagic) {
		_ = tx.Rollback()
		t.Fatalf("expected synced hot journal magic header, got %x", beforeJournal[:min(16, len(beforeJournal))])
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	beforeDB, err := os.ReadFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(beforeDB, cleanDB) {
		t.Fatal("expected committed update to modify database file before crash snapshot")
	}

	dbPath := filepath.Join(repoDir, ".pellets", "pellets.db")
	journalPath := dbPath + "-journal"
	if err := os.WriteFile(dbPath, beforeDB, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journalPath, beforeJournal, 0o600); err != nil {
		t.Fatal(err)
	}

	outFile := filepath.Join(repoDir, "should-not-exist.sqlite")
	for _, args := range [][]string{
		{"--project", "demo", "export", outFile, "--all", "--dry-run"},
		{"--project", "demo", "export", outFile, "--all"},
	} {
		res := runFoundationCLIWithBlockedStdin(t, executable, repoDir, args...)
		if res.exit != 5 || !strings.Contains(res.stderr, `"code":"database_open_failed"`) || !strings.Contains(res.stderr, "requires recovery") {
			t.Fatalf("pl %v = %+v, want exit 5 database_open_failed mentioning recovery", args, res)
		}
		if _, statErr := os.Lstat(outFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("pl %v created output file: %v", args, statErr)
		}
		afterDB, err := os.ReadFile(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterDB, beforeDB) {
			t.Fatalf("pl %v mutated hot-journal database bytes", args)
		}
		afterJournal, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("pl %v deleted or hid hot journal: %v", args, err)
		}
		if !bytes.Equal(afterJournal, beforeJournal) {
			t.Fatalf("pl %v mutated hot journal bytes", args)
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, statErr := os.Lstat(dbPath + suffix); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("pl %v created unexpected sidecar %q: %v", args, dbPath+suffix, statErr)
			}
		}
	}
}

func mustFoundationSuccess(t *testing.T, result foundationResult, command string) {
	t.Helper()
	if result.exit != 0 || result.stderr != "" {
		t.Fatalf("%s failed: %+v", command, result)
	}
	var env struct {
		SchemaVersion int    `json:"schema_version"`
		Command       string `json:"command"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &env); err != nil {
		t.Fatalf("%s invalid JSON %q: %v", command, result.stdout, err)
	}
	if env.SchemaVersion != 1 || env.Command != command {
		t.Fatalf("%s unexpected envelope: %+v", command, env)
	}
}

func decodeCompiledPelletRef(t *testing.T, result foundationResult) string {
	t.Helper()
	mustFoundationSuccess(t, result, "add")
	var env struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(result.stdout), &env); err != nil {
		t.Fatal(err)
	}
	return env.Data.ID
}
