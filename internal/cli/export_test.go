package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"pellets/internal/app"
	"pellets/internal/storage/sqlite"
)

func TestExportUsageValidationAndHelp(t *testing.T) {
	t.Parallel()
	a := New("test", ExportCommand(app.TransferManager{}))
	a.workingDirectory = func() (string, error) { panic("invalid export invocation attempted discovery") }
	a.stdin = errorReader{}

	// Help formatting & line width check.
	out, errOut, code := runRawApp(a, "export", "--help")
	if code != 0 || errOut != "" {
		t.Fatalf("export --help: exit=%d stdout=%q stderr=%q", code, out, errOut)
	}
	for _, want := range []string{"Export projects, groups, and pellets", "--pellet", "--include-targets", "--dry-run", "Examples:"} {
		if !strings.Contains(out, want) {
			t.Fatalf("export --help missing %q:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) > 88 {
			t.Fatalf("export --help line exceeds 88 cols (%d): %q", len(line), line)
		}
	}

	// Usage errors rejected strictly before discovery.
	badCases := []struct {
		args     []string
		wantCode string
	}{
		{[]string{"--json", "export"}, "missing_export_path"},
		{[]string{"--json", "export", "out.sqlite"}, "missing_selection"},
		{[]string{"--json", "export", "out.sqlite", "--all", "--group", "g1"}, "conflicting_flags"},
		{[]string{"--json", "export", "out.sqlite", "--all", "--pellet", "api-1"}, "conflicting_flags"},
		{[]string{"--json", "export", "out.sqlite", "--all", "--all"}, "duplicate_flag"},
		{[]string{"--json", "export", "out.sqlite", "--all", "--dry-run", "--dry-run"}, "duplicate_flag"},
		{[]string{"--json", "export", "out.sqlite", "--all", "--include-targets", "--include-targets"}, "duplicate_flag"},
		{[]string{"--json", "export", "out.sqlite", "--all=true"}, "unexpected_flag_value"},
		{[]string{"--json", "export", "out.sqlite", "--pellet", "not-a-ref"}, "invalid_reference"},
		{[]string{"--json", "export", "out.sqlite", "--group"}, "missing_flag_value"},
		{[]string{"--json", "export", "out.sqlite", "extra.sqlite", "--all"}, "unexpected_argument"},
		{[]string{"--json", "export", "out.sqlite", "--bogus"}, "unknown_flag"},
	}
	for _, tc := range badCases {
		stdout, stderr, exit := runRawApp(a, tc.args...)
		if exit != 2 || stdout != "" {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", tc.args, exit, stdout, stderr)
		}
		assertCompactErrorCode(t, stderr, tc.wantCode)
	}
}

func TestExportCLIDryRunOmittedTargetsPrivateContextAndWrite(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "api")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, root, "init", "-q")
	current := root
	a := projectTestApp(&current)

	// Uninitialized repo must NOT be bootstrapped by export!
	_, stderr, exit := runTestApp(a, "export", "nope.sqlite", "--all", "--dry-run")
	if exit != 3 {
		t.Fatalf("uninitialized export exit=%d stderr=%q", exit, stderr)
	}
	assertCompactErrorCode(t, stderr, "database_not_found")
	if _, err := os.Stat(filepath.Join(root, ".pellets")); !os.IsNotExist(err) {
		t.Fatalf("export bootstrapped .pellets unexpectedly: %v", err)
	}

	// Initialize project with a rename alias, groups (including empty group), pellets, and checkpoint.
	runPelletCommand(t, a, "init-db")
	runPelletCommand(t, a, "project", "show")
	runPelletCommand(t, a, "project", "rename", "svc")
	runPelletCommand(t, a, "project", "rename", "api")

	runPelletCommand(t, a, "group", "create", "parser", "--context", "# Parser\nSee svc-999.\n")
	runPelletCommand(t, a, "group", "create", "secret", "--context", "PRIVATE INSTRUCTIONS")
	runPelletCommand(t, a, "group", "create", "empty-group")

	p1 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Parse tokens", "--group", "parser"))
	p2 := decodeExportPellet(t, runPelletCommand(t, a, "add", "Secret step", "--group", "secret"))
	_ = decodeExportPellet(t, runPelletCommand(t, a, "add", "Unselected secret sibling", "--group", "secret"))
	cp := decodeExportPellet(t, runPelletCommand(t, a, "add", "Review parser", "--review-targets", p1.ID+","+p2.ID))

	// 1. Dry-run selecting checkpoint + parser (omitting p2) reports omitted target AND does not create file.
	dryPath := filepath.Join(root, "dry.sqlite")
	raw := runPelletCommand(t, a, "export", "dry.sqlite", "--group", "parser", "--pellet", cp.ID, "--dry-run")
	dryRes := decodeExportData(t, raw)
	if !dryRes.DryRun || dryRes.SourceProject != "api" {
		t.Fatalf("dry result = %+v", dryRes)
	}
	if len(dryRes.OmittedTargets) != 1 || dryRes.OmittedTargets[0].Target != p2.ID || !reflect.DeepEqual(dryRes.OmittedTargets[0].Checkpoints, []string{cp.ID}) {
		t.Fatalf("dry omitted targets = %+v", dryRes.OmittedTargets)
	}
	if _, err := os.Stat(dryPath); !os.IsNotExist(err) {
		t.Fatalf("dry-run created file: %v", err)
	}

	// 2. Real export without --include-targets fails with omitted_review_targets and creates no file.
	errJSON := runPelletError(t, a, 4, "export", "fail.sqlite", "--group", "parser", "--pellet", cp.ID)
	assertCompactErrorCode(t, errJSON, "omitted_review_targets")
	if !strings.Contains(errJSON, "--include-targets") || !strings.Contains(errJSON, p2.ID) {
		t.Fatalf("omitted error missing hint/id: %s", errJSON)
	}
	if _, err := os.Stat(filepath.Join(root, "fail.sqlite")); !os.IsNotExist(err) {
		t.Fatalf("failed export created file: %v", err)
	}

	// 3. Dry-run with --include-targets reports added_targets, implicit private context, and unresolved mention.
	rawIncDry := runPelletCommand(t, a, "export", "inc.sqlite", "--group", "parser", "--pellet", cp.ID, "--include-targets", "--dry-run")
	incDry := decodeExportData(t, rawIncDry)
	if len(incDry.OmittedTargets) != 0 || !reflect.DeepEqual(incDry.AddedTargets, []string{p2.ID}) {
		t.Fatalf("include-targets dry = %+v", incDry)
	}
	if len(incDry.PrivateContext) != 2 {
		t.Fatalf("private_context = %+v, want parser + secret", incDry.PrivateContext)
	}
	foundSecretPrivate := false
	for _, pc := range incDry.PrivateContext {
		if pc.Group == "secret" && pc.Implicit && pc.ContextBytes == len("PRIVATE INSTRUCTIONS") && reflect.DeepEqual(pc.CarriedBy, []string{p2.ID}) {
			foundSecretPrivate = true
		}
	}
	if !foundSecretPrivate {
		t.Fatalf("expected implicit private context for secret, got %+v", incDry.PrivateContext)
	}
	if len(incDry.UnresolvedMentions) != 1 || incDry.UnresolvedMentions[0].Reference != "api-999" {
		t.Fatalf("unresolved_mentions = %+v", incDry.UnresolvedMentions)
	}

	// 4. Real export with --include-targets via global --project redirect ("svc") succeeds and publishes standalone SQLite.
	outPath := filepath.Join(root, "partial.sqlite")
	rawWritten := runPelletCommand(t, a, "--project", "svc", "export", "partial.sqlite", "--group", "parser", "--pellet", cp.ID, "--include-targets")
	written := decodeExportData(t, rawWritten)
	if written.DryRun || written.ExportUUID == "" || written.ExportedAt == nil || written.PelletCount != 3 || written.GroupCount != 2 {
		t.Fatalf("written export = %+v", written)
	}
	snap, err := sqlite.ReadTransferFile(context.Background(), outPath)
	if err != nil {
		t.Fatalf("ReadTransferFile(partial.sqlite): %v", err)
	}
	if snap.Manifest.ExportUUID != written.ExportUUID || len(snap.Pellets) != 3 {
		t.Fatalf("snapshot mismatch: %+v", snap)
	}

	// 5. Re-exporting to the same existing file fails with export_path_exists without overwriting.
	errExists := runPelletError(t, a, 4, "export", "partial.sqlite", "--all")
	assertCompactErrorCode(t, errExists, "export_path_exists")

	// 6. Human output for whole-project export works cleanly.
	humanOut, humanErr, humanExit := runRawApp(a, "export", "whole.sqlite", "--all")
	if humanExit != 0 || humanErr != "" {
		t.Fatalf("human export: exit=%d stdout=%q stderr=%q", humanExit, humanOut, humanErr)
	}
	for _, want := range []string{"Exported 4 pellets and 3 groups from api", "selection: all (next number: 5)", "aliases: svc", "empty-group"} {
		if !strings.Contains(humanOut, want) {
			t.Fatalf("human output missing %q:\n%s", want, humanOut)
		}
	}
}

func decodeExportData(t *testing.T, raw string) exportData {
	t.Helper()
	var envelope struct {
		SchemaVersion int        `json:"schema_version"`
		Command       string     `json:"command"`
		Data          exportData `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("decode export JSON %q: %v", raw, err)
	}
	if envelope.SchemaVersion != 1 || envelope.Command != "export" {
		t.Fatalf("unexpected envelope: %+v", envelope)
	}
	return envelope.Data
}

func decodeExportPellet(t *testing.T, raw string) pelletData {
	t.Helper()
	var envelope struct {
		Data pelletData `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &envelope); err != nil {
		t.Fatalf("decode pellet JSON %q: %v", raw, err)
	}
	return envelope.Data
}
