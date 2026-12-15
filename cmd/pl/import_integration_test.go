package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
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

func TestCompiledImportApplyEndToEndRetriesConcurrencyAndReadiness(t *testing.T) {
	executable := buildFoundationExecutable(t)

	root := t.TempDir()
	srcRepo := filepath.Join(root, "api")
	dstRepo := filepath.Join(root, "core")
	preserveRepo := filepath.Join(root, "preserve")
	uninitRepo := filepath.Join(root, "uninit")
	for _, dir := range []string{srcRepo, dstRepo, preserveRepo, uninitRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := foundationGitCommand(dir, "init", "-q"); err != nil {
			t.Fatalf("git init %s: %v\n%s", dir, err, out)
		}
	}

	// Build source project "api" (renamed from "svc") with:
	// - parser group (with context), empty-group
	// - api-1: closed target (later purged -> missing review target!)
	// - api-2: closed target (surviving, with external-id, model, reasoning-effort)
	// - api-3: claimed (in_progress) pellet referencing svc-2 and omitted api-99
	// - api-4: deferred (maybe_later) pellet
	// - api-5: review checkpoint targeting [api-1 (purged), api-2 (closed)] -> READY
	// - api-6: review checkpoint targeting [api-2 (closed), api-3 (claimed->open)] -> NOT READY
	// - api-7: highest pellet closed and purged (so next_pellet_number = 8 with purged highest!)
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "rename", "svc"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "project", "rename", "api"), "project rename")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "group", "create", "parser", "--context", "Parser notes see svc-2 and [link](docs/api-2.md).\n"), "group create")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "group", "create", "empty-group", "--context", "Empty group context.\n"), "group create")

	pPurgedTarget := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Purged target"))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "close", pPurgedTarget), "close")

	pClosed := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Closed target",
		"--group", "parser", "--description", "SearchableClosedToken",
		"--external-id", "gh:acme/api#2", "--model", "model-a", "--reasoning-effort", "high"))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "close", pClosed), "close")

	pClaimed := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Claimed item",
		"--group", "parser", "--description", "After svc-2 see `pl show api-4`, url https://example.com/api-2, and omitted api-99."))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "start", pClaimed), "start")

	pDeferred := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Deferred item",
		"--maybe-later", "--description", "SearchableDeferredToken"))

	cpReady := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Ready review",
		"--review-targets", pPurgedTarget+","+pClosed))
	cpWaiting := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Waiting review",
		"--review-targets", pClosed+","+pClaimed))
	_ = pDeferred
	_ = cpReady
	_ = cpWaiting

	// Purge api-1 only by deleting closed api-1 directly? Better: close pHighest, purge api-1 BEFORE closing pClosed?
	// We already closed pPurgedTarget and pClosed; re-open pClosed temporarily, purge closed (purges api-1!), then re-close pClosed!
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "reopen", pClosed), "reopen")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "purge", "--project", "api", "--yes"), "purge")
	pHighest := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "add", "Purged highest"))
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "close", pHighest), "close")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "purge", "--project", "api", "--yes"), "purge")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "close", pClosed), "close")

	wholeFile := filepath.Join(root, "whole.sqlite")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, srcRepo, "export", wholeFile, "--all"), "export")

	// 0. Uninitialized repo with --apply must NEVER bootstrap .pellets.
	uninitRes := runFoundationCLIWithBlockedStdin(t, executable, uninitRepo, "import", wholeFile, "--apply", "imp_fake")
	if uninitRes.exit != 3 || !strings.Contains(uninitRes.stderr, `"code":"database_not_found"`) {
		t.Fatalf("uninitialized apply = %+v", uninitRes)
	}
	if _, err := os.Stat(filepath.Join(uninitRepo, ".pellets")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import apply bootstrapped .pellets in uninitialized repo: %v", err)
	}

	// 1. --preserve-numbers end-to-end on fresh empty repo!
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "project", "rename", "pres"), "project rename")

	presPreviewRes := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "import", wholeFile, "--preserve-numbers", "--keep-unmapped")
	mustFoundationSuccess(t, presPreviewRes, "import")
	var presPreview struct {
		Data struct {
			Applicable   bool   `json:"applicable"`
			PlanToken    string `json:"plan_token"`
			Reservations []struct {
				SourceID      string `json:"source_id"`
				DestinationID string `json:"destination_id"`
			} `json:"reservations"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(presPreviewRes.stdout), &presPreview); err != nil {
		t.Fatal(err)
	}
	if !presPreview.Data.Applicable || presPreview.Data.PlanToken == "" || len(presPreview.Data.Reservations) != 1 || presPreview.Data.Reservations[0].DestinationID != "pres-1" {
		t.Fatalf("unexpected preserve preview: %+v", presPreview.Data)
	}
	presApplyRes := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "import", wholeFile, "--preserve-numbers", "--keep-unmapped", "--apply", presPreview.Data.PlanToken)
	mustFoundationSuccess(t, presApplyRes, "import")
	if !strings.Contains(presApplyRes.stdout, `"applied":true`) || !strings.Contains(presApplyRes.stdout, `"replayed":false`) || !strings.Contains(presApplyRes.stdout, `"next_pellet_number_after":8`) {
		t.Fatalf("unexpected preserve apply output: %s", presApplyRes.stdout)
	}
	// Reserved pres-1 must NOT exist as a live pellet!
	if showMissing := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "show", "pres-1"); showMissing.exit != 3 || !strings.Contains(showMissing.stderr, `"code":"pellet_not_found"`) {
		t.Fatalf("expected pres-1 missing, got %+v", showMissing)
	}
	// Next allocated pellet must be pres-8 (preserving purged highest #7)!
	nextPresRef := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "add", "After preserve"))
	if nextPresRef != "pres-8" {
		t.Fatalf("expected pres-8 after preserve import, got %s", nextPresRef)
	}
	// Ready review pres-5 is claimable via start; waiting review pres-6 is rejected with review_checkpoint_not_ready!
	if startWait := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "start", "pres-6"); startWait.exit != 4 || !strings.Contains(startWait.stderr, `"code":"review_checkpoint_not_ready"`) {
		t.Fatalf("expected pres-6 not ready, got %+v", startWait)
	}
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "start", "pres-5"), "start")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "release", "pres-5"), "release")
	// FTS search finds closed and deferred imported pellets!
	searchClosed := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "search", "SearchableClosedToken")
	mustFoundationSuccess(t, searchClosed, "search")
	if !strings.Contains(searchClosed.stdout, `"id":"pres-2"`) {
		t.Fatalf("expected search to find closed pres-2, got %s", searchClosed.stdout)
	}
	searchDef := runFoundationCLIWithBlockedStdin(t, executable, preserveRepo, "search", "SearchableDeferredToken")
	mustFoundationSuccess(t, searchDef, "search")
	if !strings.Contains(searchDef.stdout, `"id":"pres-4"`) {
		t.Fatalf("expected search to find deferred pres-4, got %s", searchDef.stdout)
	}

	// 2. Destination "core" with existing group "parser" and core-1:
	// Test stale plan rejection after group edit, concurrent CLI apply race, replay, and --copy-again!
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "init-db"), "init-db")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "project", "show"), "project show")
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "project", "rename", "core"), "project rename")
	createGrpRes := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "group", "create", "parser", "--context", "Initial core context.\n")
	mustFoundationSuccess(t, createGrpRes, "group create")
	var grpEnv struct {
		Data struct {
			ID       int64 `json:"id"`
			Revision int64 `json:"revision"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(createGrpRes.stdout), &grpEnv); err != nil {
		t.Fatal(err)
	}
	c1 := decodeCompiledPelletRef(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "add", "Core background"))

	// Preview with --use-group parser parser --map-ref api-99 core-1
	stalePreviewRes := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--use-group", "parser", "parser", "--map-ref", "api-99", c1)
	mustFoundationSuccess(t, stalePreviewRes, "import")
	var tokEnv struct {
		Data struct {
			Applicable bool   `json:"applicable"`
			PlanToken  string `json:"plan_token"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(stalePreviewRes.stdout), &tokEnv); err != nil {
		t.Fatal(err)
	}
	if !tokEnv.Data.Applicable || tokEnv.Data.PlanToken == "" {
		t.Fatalf("expected applicable preview: %s", stalePreviewRes.stdout)
	}

	// Edit parser group context after preview -> apply MUST reject stale_import_plan!
	mustFoundationSuccess(t, runFoundationCLIWithBlockedStdin(t, executable, dstRepo,
		"group", "edit", "1", "--context", "Changed core context.\n", "--revision", "1"), "group edit")
	staleApply := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--use-group", "parser", "parser", "--map-ref", "api-99", c1, "--apply", tokEnv.Data.PlanToken)
	if staleApply.exit != 4 || !strings.Contains(staleApply.stderr, `"code":"stale_import_plan"`) {
		t.Fatalf("expected stale_import_plan after group edit, got %+v", staleApply)
	}

	// Re-preview after group edit and race two compiled CLI processes with the exact same apply token!
	freshPreviewRes := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--use-group", "parser", "parser", "--map-ref", "api-99", c1)
	mustFoundationSuccess(t, freshPreviewRes, "import")
	tokEnv.Data.PlanToken = ""
	if err := json.Unmarshal([]byte(freshPreviewRes.stdout), &tokEnv); err != nil {
		t.Fatal(err)
	}
	if !tokEnv.Data.Applicable || tokEnv.Data.PlanToken == "" {
		t.Fatalf("expected fresh token: %s", freshPreviewRes.stdout)
	}

	type cliApplyEnv struct {
		Data struct {
			Applied  bool `json:"applied"`
			Replayed bool `json:"replayed"`
			IDMap    []struct {
				SourceID      string `json:"source_id"`
				DestinationID string `json:"destination_id"`
			} `json:"id_map"`
		} `json:"data"`
	}
	var raceWG sync.WaitGroup
	raceRes := make([]foundationResult, 2)
	gate := make(chan struct{})
	for i := 0; i < 2; i++ {
		raceWG.Add(1)
		go func(idx int) {
			defer raceWG.Done()
			<-gate
			raceRes[idx] = runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
				"--use-group", "parser", "parser", "--map-ref", "api-99", c1, "--apply", tokEnv.Data.PlanToken)
		}(i)
	}
	close(gate)
	raceWG.Wait()

	var parsed [2]cliApplyEnv
	freshHits, replayHits := 0, 0
	for i := 0; i < 2; i++ {
		mustFoundationSuccess(t, raceRes[i], "import")
		if err := json.Unmarshal([]byte(raceRes[i].stdout), &parsed[i]); err != nil {
			t.Fatalf("decode race %d: %v\n%s", i, err, raceRes[i].stdout)
		}
		if !parsed[i].Data.Applied {
			t.Fatalf("race %d not applied: %+v", i, parsed[i].Data)
		}
		if parsed[i].Data.Replayed {
			replayHits++
		} else {
			freshHits++
		}
	}
	if freshHits != 1 || replayHits != 1 || !reflect.DeepEqual(parsed[0].Data.IDMap, parsed[1].Data.IDMap) {
		t.Fatalf("expected 1 fresh + 1 replay with identical IDMap: %+v vs %+v", parsed[0].Data, parsed[1].Data)
	}

	// Verify intentional repeat copy requires --copy-again and works when supplied!
	copyBlocked := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--use-group", "parser", "parser", "--rename-group", "empty-group", "empty-group-2", "--map-ref", "api-99", c1)
	mustFoundationSuccess(t, copyBlocked, "import")
	if !strings.Contains(copyBlocked.stdout, `"kind":"already_imported"`) || strings.Contains(copyBlocked.stdout, `"plan_token":"imp_`) {
		t.Fatalf("expected already_imported conflict without --copy-again: %s", copyBlocked.stdout)
	}
	copyPreview := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--copy-again", "--use-group", "parser", "parser", "--rename-group", "empty-group", "empty-group-2", "--map-ref", "api-99", c1)
	mustFoundationSuccess(t, copyPreview, "import")
	tokEnv.Data.PlanToken = ""
	if err := json.Unmarshal([]byte(copyPreview.stdout), &tokEnv); err != nil {
		t.Fatal(err)
	}
	copyApply := runFoundationCLIWithBlockedStdin(t, executable, dstRepo, "import", wholeFile,
		"--copy-again", "--use-group", "parser", "parser", "--rename-group", "empty-group", "empty-group-2", "--map-ref", "api-99", c1,
		"--apply", tokEnv.Data.PlanToken)
	mustFoundationSuccess(t, copyApply, "import")
	if !strings.Contains(copyApply.stdout, `"replayed":false`) {
		t.Fatalf("expected fresh copy-again apply: %s", copyApply.stdout)
	}
}
