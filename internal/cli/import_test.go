package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pellets/internal/app"
)

func TestImportUsageValidationAndHelp(t *testing.T) {
	t.Parallel()
	a := New("test", ImportCommand(app.TransferManager{}))
	a.workingDirectory = func() (string, error) { panic("invalid import invocation attempted discovery") }
	a.stdin = errorReader{}

	out, errOut, code := runRawApp(a, "import", "--help")
	if code != 0 || errOut != "" {
		t.Fatalf("import --help: exit=%d stdout=%q stderr=%q", code, out, errOut)
	}
	for _, want := range []string{
		"Preview or atomically apply a portable SQLite transfer file",
		"--apply",
		"--preserve-numbers",
		"--rename-group",
		"--use-group",
		"--map-ref",
		"--literal",
		"--literal-refs",
		"--keep-unmapped",
		"--copy-again",
		"Examples:",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("import --help missing %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) > 88 {
			t.Fatalf("import --help line exceeds 88 cols (%d): %q", len(line), line)
		}
	}

	badCases := []struct {
		args     []string
		wantCode string
	}{
		{[]string{"--json", "import"}, "missing_import_path"},
		{[]string{"--json", "import", "a.sqlite", "b.sqlite"}, "unexpected_argument"},
		{[]string{"--json", "import", "a.sqlite", "--apply"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--apply", "tok1", "--apply", "tok2"}, "duplicate_flag"},
		{[]string{"--json", "import", "a.sqlite", "--apply=   "}, "missing_apply_token"},
		{[]string{"--json", "import", "a.sqlite", "--preserve-numbers", "--preserve-numbers"}, "duplicate_flag"},
		{[]string{"--json", "import", "a.sqlite", "--preserve-numbers=true"}, "unexpected_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--keep-unmapped=1"}, "unexpected_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--literal-refs=1"}, "unexpected_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--copy-again=1"}, "unexpected_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--rename-group", "onlyone"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--rename-group=a", "b"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--use-group", "onlyone"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--map-ref", "api-1"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--map-ref", "badref", "core-1"}, "invalid_reference"},
		{[]string{"--json", "import", "a.sqlite", "--map-ref", "api-1", "badref"}, "invalid_reference"},
		{[]string{"--json", "import", "a.sqlite", "--literal"}, "missing_flag_value"},
		{[]string{"--json", "import", "a.sqlite", "--literal-refs", "--literal", "m_1234"}, "conflicting_flags"},
		{[]string{"--json", "import", "a.sqlite", "--literal-refs", "--map-ref", "api-8", "core-12"}, "conflicting_flags"},
		{[]string{"--json", "import", "a.sqlite", "--bogus"}, "unknown_flag"},
	}
	for _, tc := range badCases {
		stdout, stderr, exit := runRawApp(a, tc.args...)
		if exit != 2 || stdout != "" {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.args, exit, stdout, stderr)
		}
		assertCompactErrorCode(t, stderr, tc.wantCode)
	}
}

func TestImportCLIPreviewWorkflowHumanAndJSON(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	srcRoot := filepath.Join(base, "api")
	dstRoot := filepath.Join(base, "core")
	for _, dir := range []string{srcRoot, dstRoot} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, dir, "init", "-q")
	}

	current := dstRoot
	a := projectTestApp(&current)

	// 1. Uninitialized destination repo must NEVER be bootstrapped by preview!
	_, stderr, exit := runTestApp(a, "import", "missing.sqlite")
	if exit != 3 {
		t.Fatalf("uninitialized import exit=%d stderr=%q", exit, stderr)
	}
	assertCompactErrorCode(t, stderr, "database_not_found")
	if _, err := os.Stat(filepath.Join(dstRoot, ".pellets")); !os.IsNotExist(err) {
		t.Fatalf("import preview bootstrapped .pellets unexpectedly: %v", err)
	}

	// 2. Populate source project "api" (renamed from "svc") with parser group, api-1, api-2, api-3,
	// mirroring the shared spec example.
	current = srcRoot
	runPelletCommand(t, a, "init-db")
	runPelletCommand(t, a, "project", "show")
	runPelletCommand(t, a, "project", "rename", "svc")
	runPelletCommand(t, a, "project", "rename", "api")
	runPelletCommand(t, a, "group", "create", "parser", "--context", "Parser notes referencing svc-2.\n")
	p1 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Parse tokens", "--group", "parser",
		"--description", "After svc-2, run `pl show api-3`. See api-8 for background."))
	p2 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Parse expr", "--group", "parser"))
	p3 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Emit IR"))
	_ = p1
	_ = p2

	transferFile := filepath.Join(base, "parser.sqlite")
	runPelletCommand(t, a, "export", transferFile, "--group", "parser", "--pellet", p3.ID)

	// 3. Populate destination project "core" with a colliding "parser" group and one existing pellet core-1.
	current = dstRoot
	runPelletCommand(t, a, "init-db")
	runPelletCommand(t, a, "project", "show")
	runPelletCommand(t, a, "project", "rename", "core")
	runPelletCommand(t, a, "group", "create", "parser", "--context", "Existing core parser context.\n")
	c1 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Background work"))

	// 4. First preview reports BOTH group_conflict (parser) and unmapped_source_reference (api-8),
	// with applicable=false and no plan_token.
	rawBlocked := runPelletCommand(t, a, "import", transferFile)
	blocked := decodeImportPreviewData(t, rawBlocked)
	if blocked.Applicable || blocked.PlanToken != "" {
		t.Fatalf("expected blocked preview without token: %+v", blocked)
	}
	if len(blocked.Conflicts) != 2 {
		t.Fatalf("expected 2 conflicts (group + omitted api-8), got %+v", blocked.Conflicts)
	}

	// 5. Resolve both with --rename-group parser parser-v2 --map-ref api-8 core-1 -> applicable with token!
	rawOK := runPelletCommand(t, a, "import", transferFile,
		"--rename-group", "parser", "parser-v2",
		"--map-ref", "api-8", c1.ID)
	okPlan := decodeImportPreviewData(t, rawOK)
	if !okPlan.Applicable || !strings.HasPrefix(okPlan.PlanToken, "imp_") || len(okPlan.PlanToken) != 68 {
		t.Fatalf("expected applicable preview with imp_<64-hex> token: %+v", okPlan)
	}
	if len(okPlan.IDMap) != 3 || okPlan.IDMap[0].DestinationID != "core-2" || okPlan.IDMap[2].DestinationID != "core-4" {
		t.Fatalf("unexpected IDMap: %+v", okPlan.IDMap)
	}
	if len(okPlan.TextDiffs) != 2 {
		t.Fatalf("expected 2 text diffs (group context + api-1 description), got %+v", okPlan.TextDiffs)
	}

	// 6. Verify human output displays mappings, diffs, match IDs, and the exact same Apply token.
	humanOut, humanErr, humanExit := runRawApp(a, "import", transferFile,
		"--rename-group", "parser", "parser-v2",
		"--map-ref", "api-8", c1.ID)
	if humanExit != 0 || humanErr != "" {
		t.Fatalf("human import: exit=%d stdout=%q stderr=%q", humanExit, humanOut, humanErr)
	}
	for _, want := range []string{
		"Import preview: 3 pellets and 1 groups from api into core (applicable)",
		"api-1 -> core-2",
		"parser -> parser-v2  [rename",
		"-After svc-2, run `pl show api-3`. See api-8 for background.",
		"+After core-3, run `pl show core-4`. See core-1 for background.",
		"Apply token: " + okPlan.PlanToken,
	} {
		if !strings.Contains(humanOut, want) {
			t.Fatalf("human output missing %q:\n%s", want, humanOut)
		}
	}

	// 7. Malformed file rejected cleanly with invalid_transfer_file (exit 5).
	badFile := filepath.Join(base, "not-sqlite.sqlite")
	if err := os.WriteFile(badFile, []byte("not a sqlite database"), 0o600); err != nil {
		t.Fatal(err)
	}
	errJSON := runPelletError(t, a, 5, "import", badFile)
	assertCompactErrorCode(t, errJSON, "invalid_transfer_file")
}

func decodeImportPreviewData(t *testing.T, raw string) importPreviewData {
	t.Helper()
	var envelope struct {
		SchemaVersion int               `json:"schema_version"`
		Command       string            `json:"command"`
		Data          importPreviewData `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("decode import JSON %q: %v", raw, err)
	}
	if envelope.SchemaVersion != 1 || envelope.Command != "import" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	return envelope.Data
}

func decodeImportApplyData(t *testing.T, raw string) importApplyData {
	t.Helper()
	var envelope struct {
		SchemaVersion int             `json:"schema_version"`
		Command       string          `json:"command"`
		Data          importApplyData `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("decode import apply JSON %q: %v", raw, err)
	}
	if envelope.SchemaVersion != 1 || envelope.Command != "import" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	return envelope.Data
}

func TestImportCLIApplyReplayAndCopyAgainWorkflow(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	srcRoot := filepath.Join(base, "api")
	dstRoot := filepath.Join(base, "core")
	for _, dir := range []string{srcRoot, dstRoot} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		runGitTest(t, dir, "init", "-q")
	}

	current := srcRoot
	a := projectTestApp(&current)
	runPelletCommand(t, a, "init-db")
	runPelletCommand(t, a, "project", "show")
	runPelletCommand(t, a, "project", "rename", "api")
	runPelletCommand(t, a, "group", "create", "parser", "--context", "Parser notes for api-1.\n")
	p1 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Parse tokens", "--group", "parser",
		"--description", "Check api-2 for follow-up."))
	_ = decodeExportPellet(t, runPelletCommand(t, a, "add", "Parse expr", "--group", "parser"))
	_ = p1
	transferFile := filepath.Join(base, "parser.sqlite")
	runPelletCommand(t, a, "export", transferFile, "--all")

	current = dstRoot
	runPelletCommand(t, a, "init-db")
	runPelletCommand(t, a, "project", "show")
	runPelletCommand(t, a, "project", "rename", "core")
	runPelletCommand(t, a, "group", "create", "parser", "--context", "Existing core context.\n")

	// 1. Preview with --rename-group parser parser-v2 -> gets plan_token.
	preview := decodeImportPreviewData(t, runPelletCommand(t, a, "import", transferFile, "--rename-group", "parser", "parser-v2"))
	if !preview.Applicable || preview.PlanToken == "" {
		t.Fatalf("expected applicable preview: %+v", preview)
	}

	// 2. Apply via JSON -> committed fresh (replayed=false).
	applied := decodeImportApplyData(t, runPelletCommand(t, a, "import", transferFile, "--rename-group", "parser", "parser-v2", "--apply", preview.PlanToken))
	if applied.Mode != "apply" || !applied.Applied || applied.Replayed || len(applied.IDMap) != 2 || applied.IDMap[0].DestinationID != "core-1" {
		t.Fatalf("unexpected applied result: %+v", applied)
	}

	// 3. Retry same --apply TOKEN in human mode -> replayed receipt, zero new inserts!
	humanReplay, humanErr, humanExit := runRawApp(a, "import", transferFile, "--rename-group", "parser", "parser-v2", "--apply", preview.PlanToken)
	if humanExit != 0 || humanErr != "" {
		t.Fatalf("human replay: exit=%d stdout=%q stderr=%q", humanExit, humanReplay, humanErr)
	}
	for _, want := range []string{
		"Import replayed (already committed): 2 pellets and 1 groups from api into core",
		"api-1 -> core-1",
		"Receipt token: " + preview.PlanToken,
	} {
		if !strings.Contains(humanReplay, want) {
			t.Fatalf("human replay missing %q:\n%s", want, humanReplay)
		}
	}

	// 4. Re-preview without --copy-again is blocked (already_imported); apply with bad token returns import_already_applied (exit 4).
	blocked := decodeImportPreviewData(t, runPelletCommand(t, a, "import", transferFile, "--rename-group", "parser", "parser-v3"))
	if blocked.Applicable || blocked.PlanToken != "" || len(blocked.Conflicts) == 0 || blocked.Conflicts[0].Kind != "already_imported" {
		t.Fatalf("expected already_imported conflict: %+v", blocked)
	}
	errAlready := runPelletError(t, a, 4, "import", transferFile, "--rename-group", "parser", "parser-v3", "--apply", "imp_other")
	assertCompactErrorCode(t, errAlready, "import_already_applied")

	// 5. Intentional repeat copy with --copy-again + --use-group -> fresh apply succeeds!
	copyPreview := decodeImportPreviewData(t, runPelletCommand(t, a, "import", transferFile, "--copy-again", "--use-group", "parser", "parser"))
	if !copyPreview.Applicable || copyPreview.PlanToken == "" || copyPreview.PlanToken == preview.PlanToken {
		t.Fatalf("expected fresh copy-again token: %+v", copyPreview)
	}
	copyApplied := decodeImportApplyData(t, runPelletCommand(t, a, "import", transferFile, "--copy-again", "--use-group", "parser", "parser", "--apply", copyPreview.PlanToken))
	if copyApplied.Replayed || len(copyApplied.IDMap) != 2 || copyApplied.IDMap[0].DestinationID != "core-3" {
		t.Fatalf("unexpected copy-again applied result: %+v", copyApplied)
	}
}
