package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompiledImportPreviewEndToEndAndZeroWrites(t *testing.T) {
	executable := buildFoundationExecutable(t)

	root := t.TempDir()
	srcRepo := filepath.Join(root, "api")
	dstRepo := filepath.Join(root, "core")
	freshRepo := filepath.Join(root, "fresh")
	uninitRepo := filepath.Join(root, "uninit")
	for _, dir := range []string{srcRepo, dstRepo, freshRepo, uninitRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := foundationGitCommand(dir, "init", "-q"); err != nil {
			t.Fatalf("git init %s: %v\n%s", dir, err, out)
		}
	}

	// Verify help output advertises import.
	help := runFoundationCLI(t, executable, root, "--help")
	if help.exit != 0 || !strings.Contains(help.stdout, "import       Preview or atomically apply a portable SQLite transfer file.") {
		t.Fatalf("import missing from help: %+v", help)
	}

	// Build source project "api" with alias "svc", groups, pellets, checkpoint, and purged highest number.
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "rename", "svc"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "rename", "api"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "group", "create", "parser", "--context", "Parser notes see svc-2 and [doc](docs/api-2.md).\n"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "group", "create", "empty-group"), "group create")

	p1 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Parse tokens", "--group", "parser",
		"--description", "After svc-2, run `pl show api-3`. See api-9 and https://example.com/api-2 and docs/api-1.md."))
	p2 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Parse expr", "--group", "parser",
		"--description", "Back to [api-1](https://example.com/api-1)."))
	p3 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Emit IR"))
	pPurge := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Highest purged"))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "close", pPurge), "close")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "purge", "--project", "api", "--yes"), "purge")
	_ = p1
	_ = p2

	partialFile := filepath.Join(root, "partial.sqlite")
	wholeFile := filepath.Join(root, "whole.sqlite")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "export", partialFile, "--group", "parser", "--pellet", p3), "export")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "export", wholeFile, "--all"), "export")

	// 1. Uninitialized destination repo must NOT be bootstrapped.
	uninitRes := runFoundationCLIWithBlockedStdin(t, executable, uninitRepo, "import", partialFile)
	if uninitRes.exit != 3 || !strings.Contains(uninitRes.stderr, `"code":"database_not_found"`) {
		t.Fatalf("uninitialized import = %+v", uninitRes)
	}
	if _, err := os.Stat(filepath.Join(uninitRepo, ".pellets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import preview created .pellets in uninitialized repo: %v", err)
	}

	// 2. Initialize destination project "core" (renamed from "oldcore") with a colliding "parser" group and core-1.
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "project", "rename", "oldcore"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "project", "rename", "core"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "group", "create", "parser", "--context", "Existing core parser context.\n"), "group create")
	c1 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "add", "Existing background"))

	// Snapshot destination DB & WAL bytes before running a battery of preview commands!
	dstDBPath := filepath.Join(dstRepo, ".pellets", "pellets.db")
	beforeDBBytes, err := os.ReadFile(dstDBPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeWALBytes, walBeforeErr := os.ReadFile(dstDBPath + "-wal")
	if walBeforeErr != nil && !errors.Is(walBeforeErr, os.ErrNotExist) {
		t.Fatal(walBeforeErr)
	}

	// 3. Blocked preview (group conflict + omitted api-9) via redirected --project oldcore.
	blockedRes := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "--project", "oldcore", "import", partialFile)
	mustFoundationSuccess(t, blockedRes, "import")
	var blockedEnv struct {
		Data struct {
			Applicable         bool   `json:"applicable"`
			PlanToken          string `json:"plan_token"`
			DestinationProject string `json:"destination_project"`
			TextMatches        []struct {
				MatchID string `json:"match_id"`
				Owner   string `json:"owner"`
				Field   string `json:"field"`
				Token   string `json:"token"`
			} `json:"text_matches"`
			Conflicts []struct {
				Kind string `json:"kind"`
			} `json:"conflicts"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(blockedRes.stdout), &blockedEnv); err != nil {
		t.Fatal(err)
	}
	if blockedEnv.Data.Applicable || blockedEnv.Data.PlanToken != "" || blockedEnv.Data.DestinationProject != "core" || len(blockedEnv.Data.Conflicts) != 2 {
		t.Fatalf("unexpected blocked preview: %+v", blockedEnv.Data)
	}

	// Find match ID for "svc-2" in api-1.description for --literal test.
	var svc2MatchID string
	for _, m := range blockedEnv.Data.TextMatches {
		if m.Owner == "api-1" && m.Field == "description" && m.Token == "svc-2" {
			svc2MatchID = m.MatchID
			break
		}
	}
	if svc2MatchID == "" {
		t.Fatalf("did not find svc-2 match_id in %+v", blockedEnv.Data.TextMatches)
	}

	// 4. Resolved preview via --rename-group + --map-ref (using redirects!) + --literal -> deterministic apply token.
	oldC1 := strings.Replace(c1, "core-", "oldcore-", 1)
	ok1 := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "--project", "oldcore", "import", partialFile,
		"--rename-group", "parser", "parser-v2",
		"--map-ref", "svc-9", oldC1,
		"--literal", svc2MatchID)
	mustFoundationSuccess(t, ok1, "import")
	ok2 := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", partialFile,
		"--rename-group", "parser", "parser-v2",
		"--map-ref", "api-9", c1,
		"--literal", svc2MatchID)
	mustFoundationSuccess(t, ok2, "import")
	var tok1, tok2 struct {
		Data struct {
			Applicable bool   `json:"applicable"`
			PlanToken  string `json:"plan_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(ok1.stdout), &tok1); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(ok2.stdout), &tok2); err != nil {
		t.Fatal(err)
	}
	if !tok1.Data.Applicable || tok1.Data.PlanToken == "" || tok1.Data.PlanToken != tok2.Data.PlanToken {
		t.Fatalf("expected deterministic identical tokens across redirect/canonical calls: %+v vs %+v", tok1.Data, tok2.Data)
	}

	// 5. Resolved preview via --use-group + --literal-refs + --keep-unmapped succeeds with token.
	useRes := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", partialFile,
		"--use-group", "parser", "parser", "--literal-refs", "--keep-unmapped")
	mustFoundationSuccess(t, useRes, "import")
	if !strings.Contains(useRes.stdout, `"discarded_incoming_context":true`) || !strings.Contains(useRes.stdout, `"plan_token":"imp_`) {
		t.Fatalf("unexpected --use-group preview: %s", useRes.stdout)
	}

	// 6. Malformed transfer files (random bytes, live DB, companion -wal) rejected cleanly!
	junkFile := filepath.Join(root, "junk.sqlite")
	if err := os.WriteFile(junkFile, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", junkFile); res.exit != 5 || !strings.Contains(res.stderr, `"code":"invalid_transfer_file"`) {
		t.Fatalf("junk file import = %+v", res)
	}
	if res := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", dstDBPath); res.exit != 5 || !strings.Contains(res.stderr, `"code":"invalid_transfer_file"`) {
		t.Fatalf("live DB as transfer file import = %+v", res)
	}

	// 7. Ineligible --preserve-numbers rejected on non-empty dstRepo.
	if res := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile, "--preserve-numbers"); res.exit != 4 || !strings.Contains(res.stderr, `"code":"preserve_numbers_ineligible"`) {
		t.Fatalf("ineligible preserve-numbers = %+v", res)
	}

	// Verify ZERO writes occurred on destination database during all preview runs!
	afterDBBytes, err := os.ReadFile(dstDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeDBBytes, afterDBBytes) {
		t.Fatalf("destination database bytes changed during read-only import previews")
	}
	afterWALBytes, walAfterErr := os.ReadFile(dstDBPath + "-wal")
	if walBeforeErr != nil {
		if walAfterErr == nil && len(afterWALBytes) != 0 {
			t.Fatalf("import preview wrote %d WAL bytes to destination database", len(afterWALBytes))
		}
	} else if !bytes.Equal(beforeWALBytes, afterWALBytes) {
		t.Fatalf("destination WAL bytes changed during read-only import previews")
	}
	if _, statErr := os.Lstat(dstDBPath + "-journal"); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected journal file created during import previews: %v", statErr)
	}

	// 8. Eligible --preserve-numbers on fresh empty repo preserves purged gap (next_pellet_number_after == 5) and empty-group!
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, freshRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, freshRepo, "project", "show"), "project show")
	preserveRes := runFoundationCLIWithBlockedStdin(t, executable, freshRepo, "import", wholeFile, "--preserve-numbers", "--keep-unmapped")
	mustFoundationSuccess(t, preserveRes, "import")
	if !strings.Contains(preserveRes.stdout, `"next_pellet_number_after":5`) || !strings.Contains(preserveRes.stdout, `"empty-group"`) {
		t.Fatalf("unexpected --preserve-numbers preview: %s", preserveRes.stdout)
	}
}

func TestCompiledImportRejectsOlderSchemaAndHotJournalWithoutWrites(t *testing.T) {
	executable := buildFoundationExecutable(t)

	// Build a valid transfer file from a fresh source repo first.
	root := t.TempDir()
	srcRepo := filepath.Join(root, "src")
	if err := os.MkdirAll(srcRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := foundationGitCommand(srcRepo, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Task"), "add")
	transferFile := filepath.Join(root, "valid.sqlite")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "export", transferFile, "--all"), "export")

	// 1. Legacy v26 destination database must be rejected without migrating or modifying bytes.
	legacyRepo := filepath.Join(root, "legacy")
	if err := os.MkdirAll(filepath.Join(legacyRepo, ".pellets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := foundationGitCommand(legacyRepo, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	fixtureBytes, err := os.ReadFile(filepath.Join("..", "..", "internal", "storage", "sqlite", "testdata", "released-v26.db"))
	if err != nil {
		t.Fatal(err)
	}
	legacyDBPath := filepath.Join(legacyRepo, ".pellets", "pellets.db")
	if err := os.WriteFile(legacyDBPath, fixtureBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	res := runFoundationCLIWithBlockedStdin(t, executable, legacyRepo, "--project", "demo", "import", transferFile)
	if res.exit == 0 || !strings.Contains(res.stderr, `"code":"schema_version_unsupported"`) {
		t.Fatalf("legacy import = %+v, want schema_version_unsupported", res)
	}
	afterLegacy, err := os.ReadFile(legacyDBPath)
	if err != nil || !bytes.Equal(fixtureBytes, afterLegacy) {
		t.Fatalf("import preview mutated legacy database bytes")
	}
	if info, statErr := os.Lstat(legacyDBPath + "-wal"); statErr == nil && info.Size() != 0 {
		t.Fatalf("import preview wrote %d WAL bytes to legacy database", info.Size())
	}

	// 2. Hot-journal rollback database must fail safely without recovery or writes.
	hotRepo := filepath.Join(root, "hot")
	if err := os.MkdirAll(filepath.Join(hotRepo, ".pellets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := foundationGitCommand(hotRepo, "init", "-q"); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	hotDBPath := filepath.Join(hotRepo, ".pellets", "pellets.db")
	hotJournalPath := hotDBPath + "-journal"
	raw, err := sql.Open("sqlite", hotDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec("PRAGMA journal_mode = DELETE; CREATE TABLE t(x INT); INSERT INTO t VALUES (1);"); err != nil {
		_ = raw.Close()
		t.Fatal(err)
	}
	_ = raw.Close()
	hotMagic := []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
	journalPayload := make([]byte, 512)
	copy(journalPayload, hotMagic)
	if err := os.WriteFile(hotJournalPath, journalPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeHotDB, _ := os.ReadFile(hotDBPath)

	hotRes := runFoundationCLIWithBlockedStdin(t, executable, hotRepo, "--project", "demo", "import", transferFile)
	if hotRes.exit != 5 || !strings.Contains(hotRes.stderr, `"code":"database_open_failed"`) {
		t.Fatalf("hot journal import = %+v, want exit 5 database_open_failed", hotRes)
	}
	afterHotDB, _ := os.ReadFile(hotDBPath)
	afterHotJournal, err := os.ReadFile(hotJournalPath)
	if err != nil || !bytes.Equal(beforeHotDB, afterHotDB) || !bytes.Equal(journalPayload, afterHotJournal) {
		t.Fatalf("import preview modified hot-journal database or journal")
	}
}
