package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func openTestPelletRepo(t *testing.T, dbPath string) *PelletRepository {
	t.Helper()
	repo, err := OpenPelletRepository(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenPelletRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func openTestGroupRepo(t *testing.T, dbPath string) *GroupRepository {
	t.Helper()
	repo, err := OpenGroupRepository(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenGroupRepository: %v", err)
	}
	t.Cleanup(func() { _ = repo.Close() })
	return repo
}

func openTestProjectDB(t *testing.T, dbPath string) *ProjectDatabase {
	t.Helper()
	db, err := OpenProjectDatabase(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("OpenProjectDatabase: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func registerTestProject(t *testing.T, dbPath, code string) storage.ResolvedProject {
	t.Helper()
	ctx := context.Background()
	pdb := openTestProjectDB(t, dbPath)
	gitDir := domain.LocalPath{Value: "/" + code + "/.git"}
	rootDir := domain.LocalPath{Value: "/" + code}
	proj, _, err := pdb.RegisterProject(ctx, storage.ProjectRegistration{
		Code:          code,
		GitCommonDir:  gitDir,
		WorkspaceRoot: rootDir,
		GitDir:        gitDir,
	})
	if err != nil {
		t.Fatalf("RegisterProject(%s): %v", code, err)
	}
	return storage.ResolvedProject{
		Project:   proj,
		Workspace: proj.Workspaces[0],
	}
}

func exportProjectToFile(t *testing.T, dbPath, code string, sel storage.ExportSelection, filePath string) storage.TransferSnapshot {
	t.Helper()
	ctx := context.Background()
	exporter, err := OpenTransferExporter(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenTransferExporter: %v", err)
	}
	defer exporter.Close()
	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: code}, sel)
	if err != nil {
		t.Fatalf("PlanExport(%s): %v", code, err)
	}
	if _, err := WriteTransferFile(ctx, filePath, plan.Snapshot); err != nil {
		t.Fatalf("WriteTransferFile: %v", err)
	}
	snap, err := ReadTransferFile(ctx, filePath)
	if err != nil {
		t.Fatalf("ReadTransferFile: %v", err)
	}
	return snap
}

func planImportFromDB(t *testing.T, dbPath, destCode string, snap storage.TransferSnapshot, opts storage.ImportOptions) (storage.ImportPlan, error) {
	t.Helper()
	ctx := context.Background()
	imp, err := OpenTransferImporter(ctx, dbPath)
	if err != nil {
		t.Fatalf("OpenTransferImporter: %v", err)
	}
	defer imp.Close()
	return imp.PlanImport(ctx, storage.ExportProjectSelector{Code: destCode}, snap, opts)
}

func TestImportPreviewNumberingModesAndPreserveEligibility(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcGroups := openTestGroupRepo(t, srcDB)
	srcPellets := openTestPelletRepo(t, srcDB)

	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "empty-group", "Empty group notes"); err != nil {
		t.Fatal(err)
	}
	p1, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "First"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Second", Description: "After api-1"})
	if err != nil {
		t.Fatal(err)
	}
	p3, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Purged highest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProj, p3.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.PurgeClosedPellets(ctx, srcProj.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = p1
	_ = p2

	wholeFile := filepath.Join(dir, "whole.sqlite")
	wholeSnap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, wholeFile)
	partialFile := filepath.Join(dir, "partial.sqlite")
	partialSnap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{Pellets: []domain.PelletReference{p1.Reference}}, partialFile)

	// Fresh destination project ("core") with no pellets and no groups.
	dstProj := registerTestProject(t, dstDB, "core")
	// Also create a same-code fresh project ("api") in another DB to test unchanged ID mappings.
	sameCodeDB := filepath.Join(dir, "samecode.db")
	registerTestProject(t, sameCodeDB, "api")

	// 1. Default copy into fresh core: allocates 1, 2 -> next_pellet_number_after = 3 (does NOT copy purged gap).
	defaultPlan, err := planImportFromDB(t, dstDB, "core", wholeSnap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("default PlanImport: %v", err)
	}
	if !defaultPlan.Applicable || defaultPlan.PlanToken == "" {
		t.Fatalf("expected applicable default plan with token: %+v", defaultPlan)
	}
	if defaultPlan.NextPelletNumberBefore != 1 || defaultPlan.NextPelletNumberAfter != 3 {
		t.Fatalf("default next numbers = %d -> %d, want 1 -> 3", defaultPlan.NextPelletNumberBefore, defaultPlan.NextPelletNumberAfter)
	}
	if len(defaultPlan.Groups) != 1 || defaultPlan.Groups[0].SourceName != "empty-group" || defaultPlan.Groups[0].Action != storage.ImportGroupCreate {
		t.Fatalf("expected empty-group to be created: %+v", defaultPlan.Groups)
	}

	// 2. --preserve-numbers into fresh core: keeps source numbers 1, 2 AND copies next_pellet_number = 4!
	preservePlan, err := planImportFromDB(t, dstDB, "core", wholeSnap, storage.ImportOptions{PreserveNumbers: true})
	if err != nil {
		t.Fatalf("preserve PlanImport: %v", err)
	}
	if !preservePlan.Applicable || preservePlan.PlanToken == "" {
		t.Fatalf("expected applicable preserve plan: %+v", preservePlan)
	}
	if preservePlan.NextPelletNumberBefore != 1 || preservePlan.NextPelletNumberAfter != 4 {
		t.Fatalf("preserve next numbers = %d -> %d, want 1 -> 4", preservePlan.NextPelletNumberBefore, preservePlan.NextPelletNumberAfter)
	}
	if preservePlan.PlanToken == defaultPlan.PlanToken {
		t.Fatalf("preserve and default plans must produce distinct tokens")
	}

	// 3. Same-code preserve-numbers still returns explicit ID mappings even for unchanged IDs.
	samePlan, err := planImportFromDB(t, sameCodeDB, "api", wholeSnap, storage.ImportOptions{PreserveNumbers: true})
	if err != nil {
		t.Fatalf("same-code preserve PlanImport: %v", err)
	}
	if len(samePlan.IDMap) != 2 || samePlan.IDMap[0].SourceID != "api-1" || samePlan.IDMap[0].DestinationID != "api-1" {
		t.Fatalf("expected explicit mapping for unchanged IDs: %+v", samePlan.IDMap)
	}

	// 4. --preserve-numbers rejected on partial file without falling back.
	if _, err := planImportFromDB(t, dstDB, "core", partialSnap, storage.ImportOptions{PreserveNumbers: true}); domain.PublicError(err).Code != "preserve_numbers_ineligible" {
		t.Fatalf("partial preserve err = %v, want preserve_numbers_ineligible", err)
	}

	// 5. --preserve-numbers rejected when destination has a group (even with 0 pellets).
	dstGroups := openTestGroupRepo(t, dstDB)
	if _, err := dstGroups.CreateGroupWithContext(ctx, dstProj.Project, "preexisting", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := planImportFromDB(t, dstDB, "core", wholeSnap, storage.ImportOptions{PreserveNumbers: true}); domain.PublicError(err).Code != "preserve_numbers_ineligible" {
		t.Fatalf("non-empty-group preserve err = %v, want preserve_numbers_ineligible", err)
	}

	// 6. --preserve-numbers rejected when destination previously allocated and purged a pellet (next_pellet_number > 1).
	purgedDB := filepath.Join(dir, "purged.db")
	purgedProj := registerTestProject(t, purgedDB, "core")
	purgedPellets := openTestPelletRepo(t, purgedDB)
	tmpP, err := purgedPellets.CreatePellet(ctx, purgedProj, storage.NewPellet{Title: "Will purge"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := purgedPellets.TransitionPellet(ctx, purgedProj, tmpP.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := purgedPellets.PurgeClosedPellets(ctx, purgedProj.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := planImportFromDB(t, purgedDB, "core", wholeSnap, storage.ImportOptions{PreserveNumbers: true}); domain.PublicError(err).Code != "preserve_numbers_ineligible" {
		t.Fatalf("previously-allocated preserve err = %v, want preserve_numbers_ineligible", err)
	}
}

func TestImportPreviewGroupConflictsResolutionsAndStaleToken(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcGroups := openTestGroupRepo(t, srcDB)
	srcPellets := openTestPelletRepo(t, srcDB)

	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "parser", "Incoming parser context referencing api-1 and omitted api-99.\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "lexer", "Lexer context\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Parse", Group: strPtr("parser")}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Lex", Group: strPtr("lexer")}); err != nil {
		t.Fatal(err)
	}

	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstGroups := openTestGroupRepo(t, dstDB)
	existingGroup, err := dstGroups.CreateGroupWithContext(ctx, dstProj.Project, "parser", "Existing destination parser context.\n")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Unresolved collision blocks apply (no token) and reports group_conflict.
	blocked, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{KeepUnmapped: true})
	if err != nil {
		t.Fatalf("blocked PlanImport: %v", err)
	}
	if blocked.Applicable || blocked.PlanToken != "" {
		t.Fatalf("expected inapplicable plan without token, got applicable=%t token=%q", blocked.Applicable, blocked.PlanToken)
	}
	if len(blocked.Conflicts) != 1 || blocked.Conflicts[0].Kind != "group_conflict" || blocked.Conflicts[0].Group != "parser" {
		t.Fatalf("unexpected conflicts: %+v", blocked.Conflicts)
	}

	// 2. Resolve with --rename-group (chained rename: parser -> lexer, lexer -> lexer-v2) resolves all names together!
	renamed, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{
		RenameGroups: []storage.ImportGroupRule{
			{Source: "parser", Target: "lexer"},
			{Source: "lexer", Target: "lexer-v2"},
		},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("chained rename PlanImport: %v", err)
	}
	if !renamed.Applicable || renamed.PlanToken == "" {
		t.Fatalf("expected applicable chained rename plan: conflicts=%+v", renamed.Conflicts)
	}
	// Omitted api-99 in parser's imported context WAS scanned and acknowledged via --keep-unmapped.
	if len(renamed.OmittedReferences) != 1 || renamed.OmittedReferences[0].SourceReference != "api-99" {
		t.Fatalf("expected api-99 omitted reference from imported parser context: %+v", renamed.OmittedReferences)
	}

	// 3. Resolve with --use-group: discards incoming parser context (so api-99 in parser context is NOT imported/blocking!),
	// shows context diff, records discarded bytes, and binds existing group revision into token.
	reused, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{
		UseGroups: []storage.ImportGroupRule{{Source: "parser", Target: "parser"}},
	})
	if err != nil {
		t.Fatalf("use-group PlanImport: %v", err)
	}
	if !reused.Applicable || reused.PlanToken == "" {
		t.Fatalf("expected applicable use-group plan (discarded incoming context should not block on api-99): conflicts=%+v", reused.Conflicts)
	}
	var parserRes *storage.ImportGroupResolution
	for i := range reused.Groups {
		if reused.Groups[i].SourceName == "parser" {
			parserRes = &reused.Groups[i]
		}
	}
	if parserRes == nil || parserRes.Action != storage.ImportGroupUseExisting || !parserRes.DiscardedIncomingContext ||
		parserRes.ContextDiff == "" || parserRes.ExistingRevision == nil || *parserRes.ExistingRevision != existingGroup.Revision {
		t.Fatalf("unexpected parser use-group resolution: %+v", parserRes)
	}

	// 4. Editing destination group's context bumps revision and changes the plan token (stale plan detection).
	if _, err := dstGroups.EditGroupContext(ctx, dstProj.Project, existingGroup.ID, existingGroup.Revision, "Updated destination parser context.\n"); err != nil {
		t.Fatal(err)
	}
	reusedAfterEdit, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{
		UseGroups: []storage.ImportGroupRule{{Source: "parser", Target: "parser"}},
	})
	if err != nil {
		t.Fatalf("reusedAfterEdit: %v", err)
	}
	if reusedAfterEdit.PlanToken == reused.PlanToken {
		t.Fatalf("plan token must change when --use-group destination group context/revision changes")
	}

	// 5. Reject invalid group rules: unknown source, unknown destination, conflicting rules, duplicate new names, rename to existing.
	invalidRules := []struct {
		name     string
		opts     storage.ImportOptions
		wantCode string
	}{
		{"unknown source rename", storage.ImportOptions{RenameGroups: []storage.ImportGroupRule{{Source: "nope", Target: "x"}}}, "group_not_found"},
		{"unknown source use", storage.ImportOptions{UseGroups: []storage.ImportGroupRule{{Source: "nope", Target: "parser"}}}, "group_not_found"},
		{"unknown dest use", storage.ImportOptions{UseGroups: []storage.ImportGroupRule{{Source: "parser", Target: "nope"}}}, "group_not_found"},
		{"rename to existing", storage.ImportOptions{RenameGroups: []storage.ImportGroupRule{{Source: "lexer", Target: "parser"}}}, "group_conflict"},
		{"both rename and use", storage.ImportOptions{
			RenameGroups: []storage.ImportGroupRule{{Source: "parser", Target: "p2"}},
			UseGroups:    []storage.ImportGroupRule{{Source: "parser", Target: "parser"}},
		}, "conflicting_group_rule"},
		{"duplicate new name with default", storage.ImportOptions{
			RenameGroups: []storage.ImportGroupRule{{Source: "parser", Target: "lexer"}},
		}, "duplicate_group_name"},
		{"duplicate new name two renames", storage.ImportOptions{
			RenameGroups: []storage.ImportGroupRule{
				{Source: "parser", Target: "same"},
				{Source: "lexer", Target: "same"},
			},
		}, "duplicate_group_name"},
	}
	for _, tc := range invalidRules {
		if _, err := planImportFromDB(t, dstDB, "core", snap, tc.opts); domain.PublicError(err).Code != tc.wantCode {
			t.Errorf("%s: got err=%v (code=%s), want %s", tc.name, err, domain.PublicError(err).Code, tc.wantCode)
		}
	}
}

func TestImportPreviewCyclicSameProjectRedirectsOmittedAndLiteral(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shared.db")

	// Source/dest project "api" with alias "svc", plus another project "other" in same DB.
	apiProj := registerTestProject(t, dbPath, "svc")
	pdb := openTestProjectDB(t, dbPath)
	renamed, err := pdb.RenameProject(ctx, storage.ProjectRenameRequest{
		ProjectID: apiProj.Project.ID,
		NewCode:   "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	apiProj.Project = renamed.Project

	pellets := openTestPelletRepo(t, dbPath)
	// api-1 mentions api-2 (included), svc-1 (self via alias), api-3 (omitted, exists in DB),
	// api-4 (omitted, will match newly allocated api-4!), and a protected URL containing api-3.
	p1, err := pellets.CreatePellet(ctx, apiProj, storage.NewPellet{
		Title:       "Work on svc-2 and api-1",
		Description: "Swap with api-2, self svc-1, omitted api-3, new-alloc api-4, url https://ex.com/api-3, path docs/api-2.md, code `pl show api-2`.",
		ExternalID:  strPtr("api-1"),
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := pellets.CreatePellet(ctx, apiProj, storage.NewPellet{
		Title:       "Back to api-1",
		Description: "Links [check api-1](https://ex.com/api-1) and api-3.",
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, err := pellets.CreatePellet(ctx, apiProj, storage.NewPellet{
		Title: "Omitted existing target",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = p3

	// Export only api-1 and api-2 (omitting api-3; next_pellet_number in api is 4).
	snap := exportProjectToFile(t, dbPath, "api", storage.ExportSelection{
		Pellets: []domain.PelletReference{p1.Reference, p2.Reference},
	}, filepath.Join(dir, "same.sqlite"))

	// 1. Preview importing into the SAME project (via redirect "svc"):
	// api-1 -> api-4, api-2 -> api-5.
	preview, err := planImportFromDB(t, dbPath, "svc", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("same-project PlanImport: %v", err)
	}
	if preview.DestinationProject != "api" {
		t.Fatalf("destination project = %q, want canonical api", preview.DestinationProject)
	}
	if preview.Applicable || preview.PlanToken != "" {
		t.Fatalf("expected unmapped api-3 and api-4 to block apply: %+v", preview)
	}
	if len(preview.IDMap) != 2 || preview.IDMap[0].DestinationID != "api-4" || preview.IDMap[1].DestinationID != "api-5" {
		t.Fatalf("unexpected IDMap: %+v", preview.IDMap)
	}

	// Verify api-3 resolves in destination DB AND api-4 matches newly allocated api-4 (from api-1)!
	omittedByRef := make(map[string]storage.ImportOmittedReference)
	for _, om := range preview.OmittedReferences {
		omittedByRef[om.SourceReference] = om
	}
	if !omittedByRef["api-3"].ResolvesInDestDB || !reflect.DeepEqual(omittedByRef["api-3"].DestDBMatches, []string{"api-3"}) {
		t.Fatalf("expected api-3 to resolve in dest DB: %+v", omittedByRef["api-3"])
	}
	if !omittedByRef["api-4"].MatchesNewAllocation || !reflect.DeepEqual(omittedByRef["api-4"].NewAllocationIDs, []string{"api-4"}) {
		t.Fatalf("expected api-4 to match newly allocated api-4: %+v", omittedByRef["api-4"])
	}

	// Verify single-pass simultaneous rewrite of p1 title/description & protected URL/path untouched & external_id untouched.
	if preview.PlannedPellets[0].RewrittenTitle != "Work on api-5 and api-4" {
		t.Fatalf("p1 rewritten title = %q", preview.PlannedPellets[0].RewrittenTitle)
	}
	wantP1Desc := "Swap with api-5, self api-4, omitted api-3, new-alloc api-4, url https://ex.com/api-3, path docs/api-2.md, code `pl show api-5`."
	if preview.PlannedPellets[0].RewrittenDesc != wantP1Desc {
		t.Fatalf("p1 rewritten desc:\ngot:  %q\nwant: %q", preview.PlannedPellets[0].RewrittenDesc, wantP1Desc)
	}
	if preview.PlannedPellets[1].RewrittenDesc != "Links [check api-4](https://ex.com/api-1) and api-3." {
		t.Fatalf("p2 rewritten desc = %q", preview.PlannedPellets[1].RewrittenDesc)
	}

	// 2. Map api-3 -> api-1 (via source redirect svc-3 and dest redirect svc-1!) AND api-4 -> api-2 (cyclic!),
	// WITHOUT --keep-unmapped: the PROTECTED URL https://ex.com/api-3 STILL blocks apply!
	mapOnly, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{
		MapRefs: []storage.ImportRefRule{
			{Old: domain.PelletReference{ProjectCode: "svc", Number: 3}, Existing: domain.PelletReference{ProjectCode: "svc", Number: 1}},
			{Old: domain.PelletReference{ProjectCode: "api", Number: 4}, Existing: domain.PelletReference{ProjectCode: "api", Number: 2}},
		},
	})
	if err != nil {
		t.Fatalf("mapOnly PlanImport: %v", err)
	}
	if mapOnly.Applicable || mapOnly.PlanToken != "" {
		t.Fatalf("protected omitted match https://ex.com/api-3 must still block without --keep-unmapped")
	}
	if len(mapOnly.Conflicts) != 1 || mapOnly.Conflicts[0].SourceReference != "api-3" {
		t.Fatalf("expected exactly 1 conflict for protected api-3, got %+v", mapOnly.Conflicts)
	}
	// Verify cyclic simultaneous replacement: api-1 -> api-4 AND api-4 -> api-2 in ONE pass!
	wantCyclicDesc := "Swap with api-5, self api-4, omitted api-1, new-alloc api-2, url https://ex.com/api-3, path docs/api-2.md, code `pl show api-5`."
	if mapOnly.PlannedPellets[0].RewrittenDesc != wantCyclicDesc {
		t.Fatalf("cyclic desc:\ngot:  %q\nwant: %q", mapOnly.PlannedPellets[0].RewrittenDesc, wantCyclicDesc)
	}

	// 3. Adding --keep-unmapped acknowledges the protected api-3 match and produces an applicable plan + token!
	// And passing canonical --map-ref api-3 api-1 produces the EXACT same token as redirect --map-ref svc-3 svc-1!
	resolvedRedirect, err := planImportFromDB(t, dbPath, "svc", snap, storage.ImportOptions{
		MapRefs: []storage.ImportRefRule{
			{Old: domain.PelletReference{ProjectCode: "svc", Number: 3}, Existing: domain.PelletReference{ProjectCode: "svc", Number: 1}},
			{Old: domain.PelletReference{ProjectCode: "api", Number: 4}, Existing: domain.PelletReference{ProjectCode: "api", Number: 2}},
		},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("resolvedRedirect: %v", err)
	}
	resolvedCanonical, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{
		MapRefs: []storage.ImportRefRule{
			{Old: domain.PelletReference{ProjectCode: "api", Number: 3}, Existing: domain.PelletReference{ProjectCode: "api", Number: 1}},
			{Old: domain.PelletReference{ProjectCode: "api", Number: 4}, Existing: domain.PelletReference{ProjectCode: "api", Number: 2}},
		},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("resolvedCanonical: %v", err)
	}
	if !resolvedRedirect.Applicable || resolvedRedirect.PlanToken == "" || resolvedRedirect.PlanToken != resolvedCanonical.PlanToken {
		t.Fatalf("expected identical tokens for canonical and redirect spellings: %q vs %q", resolvedRedirect.PlanToken, resolvedCanonical.PlanToken)
	}

	// 4. --literal MATCH_ID keeps one specific match unchanged; unknown ID is rejected.
	var targetMatchID string
	for _, m := range preview.TextMatches {
		if m.Owner == "api-1" && m.Field == "title" && m.Token == "svc-2" {
			targetMatchID = m.MatchID
			break
		}
	}
	if targetMatchID == "" {
		t.Fatalf("did not find svc-2 match in api-1 title: %+v", preview.TextMatches)
	}
	litPlan, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{
		LiteralMatchIDs: []string{targetMatchID},
		KeepUnmapped:    true,
	})
	if err != nil {
		t.Fatalf("litPlan: %v", err)
	}
	if litPlan.PlannedPellets[0].RewrittenTitle != "Work on svc-2 and api-4" {
		t.Fatalf("--literal failed to keep svc-2 unchanged: %q", litPlan.PlannedPellets[0].RewrittenTitle)
	}
	if _, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{
		LiteralMatchIDs: []string{"m_0000000000000000"},
	}); domain.PublicError(err).Code != "unknown_match_id" {
		t.Fatalf("expected unknown_match_id, got %v", err)
	}

	// 5. --literal-refs disables ALL free-text substitutions while still returning IDMap and blocking omitted refs unless --keep-unmapped.
	litAllBlocked, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{LiteralRefs: true})
	if err != nil {
		t.Fatalf("litAllBlocked: %v", err)
	}
	if litAllBlocked.Applicable || litAllBlocked.PlanToken != "" {
		t.Fatalf("--literal-refs with omitted refs must still block without --keep-unmapped")
	}
	litAllOK, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{LiteralRefs: true, KeepUnmapped: true})
	if err != nil {
		t.Fatalf("litAllOK: %v", err)
	}
	if !litAllOK.Applicable || len(litAllOK.TextDiffs) != 0 || litAllOK.PlannedPellets[0].RewrittenTitle != "Work on svc-2 and api-1" {
		t.Fatalf("unexpected --literal-refs plan: diffs=%d title=%q", len(litAllOK.TextDiffs), litAllOK.PlannedPellets[0].RewrittenTitle)
	}

	// 6. Reject invalid --map-ref rules: included record, conflicting alias rules, foreign project, missing target.
	badMaps := []struct {
		name     string
		rules    []storage.ImportRefRule
		wantCode string
	}{
		{"override included", []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "svc", Number: 1}, Existing: domain.PelletReference{ProjectCode: "api", Number: 3}}}, "map_ref_included_pellet"},
		{"conflicting alias rules", []storage.ImportRefRule{
			{Old: domain.PelletReference{ProjectCode: "api", Number: 3}, Existing: domain.PelletReference{ProjectCode: "api", Number: 1}},
			{Old: domain.PelletReference{ProjectCode: "svc", Number: 3}, Existing: domain.PelletReference{ProjectCode: "api", Number: 2}},
		}, "conflicting_map_ref"},
		{"foreign source ref", []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "other", Number: 1}, Existing: domain.PelletReference{ProjectCode: "api", Number: 1}}}, "reference_project_mismatch"},
		{"foreign dest ref", []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "api", Number: 3}, Existing: domain.PelletReference{ProjectCode: "other", Number: 1}}}, "reference_project_mismatch"},
		{"missing dest pellet", []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "api", Number: 3}, Existing: domain.PelletReference{ProjectCode: "api", Number: 999}}}, "pellet_not_found"},
	}
	for _, tc := range badMaps {
		if _, err := planImportFromDB(t, dbPath, "api", snap, storage.ImportOptions{MapRefs: tc.rules}); domain.PublicError(err).Code != tc.wantCode {
			t.Errorf("%s: got err=%v (code=%s), want %s", tc.name, err, domain.PublicError(err).Code, tc.wantCode)
		}
	}
}

func TestImportPreviewCheckpointsLifecycleQueueAndMissingTargetRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)

	pClosed, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Target closed"})
	if err != nil {
		t.Fatal(err)
	}
	pClaimed, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Target claimed", Description: "Ref api-1"})
	if err != nil {
		t.Fatal(err)
	}
	pDeferred, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Deferred work", Status: domain.PelletMaybeLater})
	if err != nil {
		t.Fatal(err)
	}
	cpReady, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Review closed api-1",
		ReviewTargets: []domain.PelletReference{pClosed.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}
	cpNotReady, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Review both",
		ReviewTargets: []domain.PelletReference{pClosed.Reference, pClaimed.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Register a second workspace on the same project so two pellets can be in_progress simultaneously.
	srcPDB := openTestProjectDB(t, srcDB)
	ws2Proj, _, err := srcPDB.RegisterProject(ctx, storage.ProjectRegistration{
		Code:          "api",
		GitCommonDir:  srcProj.Project.GitCommonDir,
		WorkspaceRoot: domain.LocalPath{Value: "/api-wt2"},
		GitDir:        domain.LocalPath{Value: "/api/.git/worktrees/wt2"},
	})
	if err != nil {
		t.Fatal(err)
	}
	srcProjWT2 := storage.ResolvedProject{Project: ws2Proj, Workspace: ws2Proj.Workspaces[1]}

	if _, err := srcPellets.TransitionPellet(ctx, srcProj, pClosed.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProj, pClaimed.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProjWT2, cpReady.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart}); err != nil {
		t.Fatal(err)
	}
	_ = pDeferred
	_ = cpNotReady

	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "cp.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	if _, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Existing active"}); err != nil {
		t.Fatal(err)
	}

	// Preview with --literal-refs to verify structured review checkpoint scope STILL uses the ID map!
	plan, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{LiteralRefs: true})
	if err != nil {
		t.Fatalf("PlanImport: %v", err)
	}
	if !plan.Applicable || plan.PlanToken == "" {
		t.Fatalf("expected applicable plan: %+v", plan.Conflicts)
	}
	if plan.Queue.ExistingActiveCount != 1 || plan.Queue.AppendedActiveCount != 3 || plan.Queue.ClosedCount != 1 || plan.Queue.MaybeLaterCount != 1 {
		t.Fatalf("unexpected queue plan: %+v", plan.Queue)
	}
	if len(plan.LifecycleChanges) != 2 {
		t.Fatalf("expected 2 in_progress -> open lifecycle changes, got %+v", plan.LifecycleChanges)
	}
	if len(plan.ReviewCheckpoints) != 2 {
		t.Fatalf("expected 2 review checkpoints, got %+v", plan.ReviewCheckpoints)
	}
	// cpReady (api-4 -> core-5) targets only pClosed (api-1 -> core-2) -> ready=true!
	if !plan.ReviewCheckpoints[0].Ready || plan.ReviewCheckpoints[0].Targets[0].DestinationSelectedReference != "core-2" {
		t.Fatalf("unexpected cpReady plan: %+v", plan.ReviewCheckpoints[0])
	}
	// cpNotReady (api-5 -> core-6) targets pClosed (core-2, ready) and pClaimed (core-3, open -> target_incomplete) -> ready=false!
	if plan.ReviewCheckpoints[1].Ready || plan.ReviewCheckpoints[1].Targets[1].Reason != "target_incomplete" {
		t.Fatalf("unexpected cpNotReady plan: %+v", plan.ReviewCheckpoints[1])
	}

	// Now purge pClosed in source, re-export (creates a missing target target_missing=1),
	// and verify import reserves an unused number for api-1 without creating a live pellet,
	// preserves target_missing readiness, and still flags the free-text mention of purged api-1
	// until acknowledged with --keep-unmapped.
	if _, err := srcPellets.PurgeClosedPellets(ctx, srcProj.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	missingSnap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "missing.sqlite"))
	missingBlocked, err := planImportFromDB(t, dstDB, "core", missingSnap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planImportFromDB missing blocked: %v", err)
	}
	if missingBlocked.Applicable || len(missingBlocked.Reservations) != 1 || missingBlocked.Reservations[0].DestinationID != "core-2" {
		t.Fatalf("expected unmapped conflict + core-2 reservation, got applicable=%t reservations=%+v conflicts=%+v",
			missingBlocked.Applicable, missingBlocked.Reservations, missingBlocked.Conflicts)
	}
	missingPlan, err := planImportFromDB(t, dstDB, "core", missingSnap, storage.ImportOptions{KeepUnmapped: true})
	if err != nil {
		t.Fatalf("planImportFromDB missing keep-unmapped: %v", err)
	}
	if !missingPlan.Applicable || missingPlan.PlanToken == "" {
		t.Fatalf("expected applicable missing-target plan, got conflicts=%+v", missingPlan.Conflicts)
	}
	if len(missingPlan.Reservations) != 1 || missingPlan.Reservations[0].SourceID != "api-1" || missingPlan.Reservations[0].DestinationID != "core-2" {
		t.Fatalf("unexpected missing-target reservation: %+v", missingPlan.Reservations)
	}
	if len(missingPlan.ReviewCheckpoints) != 2 ||
		!missingPlan.ReviewCheckpoints[0].Ready ||
		!missingPlan.ReviewCheckpoints[0].Targets[0].Missing ||
		missingPlan.ReviewCheckpoints[0].Targets[0].Reason != "target_missing" ||
		missingPlan.ReviewCheckpoints[0].Targets[0].DestinationSelectedReference != "core-2" ||
		missingPlan.ReviewCheckpoints[1].Ready {
		t.Fatalf("unexpected missing-target checkpoint plans: %+v", missingPlan.ReviewCheckpoints)
	}

	// Also verify internal reservation allocator keeps distinct missing target reservations in ascending order & preserve mode.
	allocDefault, err := allocateImportNumbers("api", "core", missingSnap.Manifest, missingSnap.Pellets, missingSnap.Targets, 10, false)
	if err != nil {
		t.Fatalf("allocateImportNumbers default: %v", err)
	}
	if len(allocDefault.reservations) != 1 || allocDefault.reservations[0].SourceID != "api-1" || allocDefault.reservations[0].DestinationID != "core-10" {
		t.Fatalf("unexpected default reservation: %+v", allocDefault.reservations)
	}
	allocPreserve, err := allocateImportNumbers("api", "core", missingSnap.Manifest, missingSnap.Pellets, missingSnap.Targets, 1, true)
	if err != nil {
		t.Fatalf("allocateImportNumbers preserve: %v", err)
	}
	if len(allocPreserve.reservations) != 1 || allocPreserve.reservations[0].DestinationID != "core-1" || allocPreserve.nextNumberAfter != *missingSnap.Manifest.NextPelletNumber {
		t.Fatalf("unexpected preserve reservation: %+v", allocPreserve)
	}
}

func TestImportPreviewFieldSizeValidationAfterSubstitution(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)
	nextNum := int64(2)
	rank := int64(1)
	gKey := int64(1)
	// Build a valid 1 MiB - 2 byte context containing "a-1" (3 bytes).
	// Substituting "a-1" -> "longproject-1" (13 bytes) pushes it 8 bytes over 1 MiB!
	ctxText := strings.Repeat("x", storage.MaxGroupContextBytes-5) + " a-1 "
	if len(ctxText) != storage.MaxGroupContextBytes {
		t.Fatalf("setup len = %d", len(ctxText))
	}
	snap := storage.TransferSnapshot{
		Digest: strings.Repeat("a", 64),
		Manifest: storage.TransferManifest{
			ExportUUID:       "11111111-1111-4111-8111-111111111111",
			FormatVersion:    storage.TransferFormatVersion,
			ExportedAt:       now,
			SourceCode:       "a",
			SelectionMode:    storage.TransferSelectionAll,
			NextPelletNumber: &nextNum,
		},
		Groups: []storage.TransferGroup{{GroupKey: gKey, Name: "big", Context: ctxText}},
		Pellets: []storage.TransferPellet{{
			SourceNumber: 1,
			GroupKey:     &gKey,
			Kind:         domain.PelletOrdinary,
			Title:        "Task",
			Status:       domain.PelletOpen,
			ActiveRank:   &rank,
			CreatedAt:    now,
			UpdatedAt:    now,
		}},
	}
	dest := storage.ImportDestinationState{
		DatabaseID:       "22222222-2222-4222-8222-222222222222",
		ProjectID:        1,
		ProjectCode:      "longproject",
		NextPelletNumber: 1,
	}

	plan, err := BuildImportPlan(snap, dest, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("BuildImportPlan: %v", err)
	}
	if plan.Applicable || plan.PlanToken != "" {
		t.Fatalf("oversized substituted group context must block apply")
	}
	if len(plan.Conflicts) != 1 || plan.Conflicts[0].Kind != "field_size_exceeded" {
		t.Fatalf("expected field_size_exceeded conflict, got %+v", plan.Conflicts)
	}

	// Using --literal-refs keeps it at 1 MiB so it succeeds cleanly!
	litPlan, err := BuildImportPlan(snap, dest, storage.ImportOptions{LiteralRefs: true})
	if err != nil {
		t.Fatalf("BuildImportPlan literal-refs: %v", err)
	}
	if !litPlan.Applicable || litPlan.PlanToken == "" {
		t.Fatalf("expected applicable plan with --literal-refs: %+v", litPlan.Conflicts)
	}
}

func TestImportPreviewReadOnlyZeroWritesLegacyAndHotJournal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()

	// 1. Legacy v26 database must be rejected without migrating or modifying bytes.
	legacyBytes, err := os.ReadFile(filepath.Join("testdata", "released-v26.db"))
	if err != nil {
		t.Fatalf("read legacy fixture: %v", err)
	}
	legacyPath := filepath.Join(dir, "legacy.db")
	if err := os.WriteFile(legacyPath, legacyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenTransferImporter(ctx, legacyPath); domain.PublicError(err).Code != "schema_version_unsupported" {
		t.Fatalf("legacy OpenTransferImporter err = %v, want schema_version_unsupported", err)
	}
	afterLegacy, err := os.ReadFile(legacyPath)
	if err != nil || !bytes.Equal(legacyBytes, afterLegacy) {
		t.Fatalf("legacy DB modified by read-only importer")
	}

	// 2. Rollback-mode database with a hot journal must fail safely without recovery or writes.
	hotDBPath := filepath.Join(dir, "hot.db")
	hotJournalPath := hotDBPath + "-journal"
	db, err := sql.Open(driverName, hotDBPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode = DELETE; CREATE TABLE t(x INT); INSERT INTO t VALUES (1);"); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()
	// Create a valid-looking non-empty hot journal header (SQLite hot journal magic).
	journalMagic := []byte{0xd9, 0xd5, 0x05, 0xf9, 0x20, 0xa1, 0x63, 0xd7}
	journalPayload := make([]byte, 512)
	copy(journalPayload, journalMagic)
	if err := os.WriteFile(hotJournalPath, journalPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	beforeHotDB, _ := os.ReadFile(hotDBPath)
	beforeHotJournal, _ := os.ReadFile(hotJournalPath)

	if _, err := OpenTransferImporter(ctx, hotDBPath); domain.PublicError(err).Code != "database_open_failed" {
		t.Fatalf("hot journal OpenTransferImporter err = %v, want database_open_failed", err)
	}
	afterHotDB, _ := os.ReadFile(hotDBPath)
	afterHotJournal, _ := os.ReadFile(hotJournalPath)
	if !bytes.Equal(beforeHotDB, afterHotDB) || !bytes.Equal(beforeHotJournal, afterHotJournal) {
		t.Fatalf("hot journal DB or journal modified by read-only importer")
	}
}

func TestImportPreviewCrossProjectOmittedCollisionAndTokenBindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shared.db")

	// Shared database with both "api" and "core".
	apiProj := registerTestProject(t, dbPath, "api")
	coreProj := registerTestProject(t, dbPath, "core")
	pellets := openTestPelletRepo(t, dbPath)

	a1, err := pellets.CreatePellet(ctx, apiProj, storage.NewPellet{
		Title:       "Exported task",
		Description: "Depends on api-2 and api-99.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pellets.CreatePellet(ctx, apiProj, storage.NewPellet{Title: "Omitted in api"}); err != nil {
		t.Fatal(err)
	}
	c1, err := pellets.CreatePellet(ctx, coreProj, storage.NewPellet{Title: "Existing core target"})
	if err != nil {
		t.Fatal(err)
	}

	snap := exportProjectToFile(t, dbPath, "api", storage.ExportSelection{
		Pellets: []domain.PelletReference{a1.Reference},
	}, filepath.Join(dir, "cross.sqlite"))

	// 1. Preview importing into "core" (in the same DB where "api" still exists):
	// api-2 resolves in destination DB (in project "api"), while api-99 does not exist.
	preview, err := planImportFromDB(t, dbPath, "core", snap, storage.ImportOptions{KeepUnmapped: true})
	if err != nil {
		t.Fatalf("PlanImport: %v", err)
	}
	if !preview.Applicable || preview.PlanToken == "" {
		t.Fatalf("expected applicable preview: %+v", preview.Conflicts)
	}
	omByRef := make(map[string]storage.ImportOmittedReference)
	for _, om := range preview.OmittedReferences {
		omByRef[om.SourceReference] = om
	}
	if !omByRef["api-2"].ResolvesInDestDB || !reflect.DeepEqual(omByRef["api-2"].DestDBMatches, []string{"api-2"}) {
		t.Fatalf("expected api-2 to resolve in shared destination DB: %+v", omByRef["api-2"])
	}
	if omByRef["api-99"].ResolvesInDestDB {
		t.Fatalf("expected api-99 not to resolve in DB: %+v", omByRef["api-99"])
	}

	// 2. Deterministic token check: repeated preview produces identical token.
	preview2, err := planImportFromDB(t, dbPath, "core", snap, storage.ImportOptions{KeepUnmapped: true})
	if err != nil {
		t.Fatalf("PlanImport repeat: %v", err)
	}
	if preview.PlanToken != preview2.PlanToken {
		t.Fatalf("non-deterministic token: %q vs %q", preview.PlanToken, preview2.PlanToken)
	}

	// 3. Token binds --map-ref target row state: editing core-1 changes the token!
	mappedBefore, err := planImportFromDB(t, dbPath, "core", snap, storage.ImportOptions{
		MapRefs:      []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "api", Number: 2}, Existing: c1.Reference}},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("mappedBefore: %v", err)
	}
	if _, err := pellets.UpdatePellet(ctx, coreProj, c1.Reference, storage.PelletChanges{Title: strPtr("Edited core target")}); err != nil {
		t.Fatal(err)
	}
	mappedAfter, err := planImportFromDB(t, dbPath, "core", snap, storage.ImportOptions{
		MapRefs:      []storage.ImportRefRule{{Old: domain.PelletReference{ProjectCode: "api", Number: 2}, Existing: c1.Reference}},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("mappedAfter: %v", err)
	}
	if mappedBefore.PlanToken == mappedAfter.PlanToken {
		t.Fatalf("plan token must change when --map-ref target row changes")
	}

	// 4. Token binds omitted reference DB lookup state under --keep-unmapped:
	// editing api-2 changes the token of the --keep-unmapped preview!
	if _, err := pellets.UpdatePellet(ctx, apiProj, domain.PelletReference{ProjectCode: "api", Number: 2}, storage.PelletChanges{Title: strPtr("Edited api-2")}); err != nil {
		t.Fatal(err)
	}
	previewAfterEdit, err := planImportFromDB(t, dbPath, "core", snap, storage.ImportOptions{KeepUnmapped: true})
	if err != nil {
		t.Fatalf("previewAfterEdit: %v", err)
	}
	if previewAfterEdit.PlanToken == preview.PlanToken {
		t.Fatalf("plan token must change when omitted reference matched row changes")
	}
}

func TestImportPreviewTokenBindsDatabaseIdentity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB1 := filepath.Join(dir, "dst1.db")
	dstDB2 := filepath.Join(dir, "dst2.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:       "Portable task",
		Description: "See https://example.com/?q='api-1' and docs/(api-1).md and api-1.",
	}); err != nil {
		t.Fatal(err)
	}
	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "id.sqlite"))

	// Create two independent destination databases with identical project_id (1),
	// code ("core"), next_pellet_number (1), and zero rows.
	registerTestProject(t, dstDB1, "core")
	registerTestProject(t, dstDB2, "core")

	plan1, err := planImportFromDB(t, dstDB1, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("plan1: %v", err)
	}
	plan2, err := planImportFromDB(t, dstDB2, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("plan2: %v", err)
	}
	if !plan1.Applicable || !plan2.Applicable || plan1.PlanToken == "" || plan2.PlanToken == "" {
		t.Fatalf("expected applicable plans with tokens: p1=%+v p2=%+v", plan1.Conflicts, plan2.Conflicts)
	}
	if plan1.DestinationProjectID != plan2.DestinationProjectID || plan1.DestinationProject != plan2.DestinationProject {
		t.Fatalf("test setup expected identical project_id and code: (%d,%q) vs (%d,%q)",
			plan1.DestinationProjectID, plan1.DestinationProject, plan2.DestinationProjectID, plan2.DestinationProject)
	}
	if plan1.DestinationDatabaseID == "" || plan2.DestinationDatabaseID == "" || plan1.DestinationDatabaseID == plan2.DestinationDatabaseID {
		t.Fatalf("expected distinct non-empty destination database IDs, got %q vs %q", plan1.DestinationDatabaseID, plan2.DestinationDatabaseID)
	}
	if plan1.PlanToken == plan2.PlanToken {
		t.Fatalf("independent databases produced identical plan token %q", plan1.PlanToken)
	}

	// Also verify the protected URL apostrophe and parenthesized path stayed untouched in the preview rewrite.
	rewritten := plan1.PlannedPellets[0].RewrittenDesc
	wantRewritten := "See https://example.com/?q='api-1' and docs/(api-1).md and core-1."
	if rewritten != wantRewritten {
		t.Fatalf("rewritten description = %q, want %q", rewritten, wantRewritten)
	}
}

func TestImportPreviewTokenBindsQueuePlanningAndLifecycleState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Incoming active"}); err != nil {
		t.Fatal(err)
	}
	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "queue.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	p1, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Unreferenced active 1"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Unreferenced active 2"})
	if err != nil {
		t.Fatal(err)
	}

	planOpen, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planOpen: %v", err)
	}
	if !planOpen.Applicable || planOpen.Queue.ExistingActiveCount != 2 || planOpen.Queue.RebalanceRequired {
		t.Fatalf("unexpected initial plan: queue=%+v", planOpen.Queue)
	}

	// 1. Closing an unreferenced non-tail pellet changes existing_active_count (2 -> 1) and must invalidate token.
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, p1.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	planAfterClose, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planAfterClose: %v", err)
	}
	if planAfterClose.Queue.ExistingActiveCount != 1 {
		t.Fatalf("expected existing_active_count=1 after close, got %+v", planAfterClose.Queue)
	}
	if planAfterClose.PlanToken == planOpen.PlanToken {
		t.Fatalf("plan token must change when unreferenced destination pellet is closed")
	}

	// 2. Raising max priority near MaxInt64 changes rebalance_required (false -> true) without changing active count,
	// and must invalidate token.
	if _, err := dstPellets.db.ExecContext(ctx,
		`UPDATE pellets SET priority = ? WHERE project_id = ? AND number = ?`,
		int64(math.MaxInt64-domain.PelletPriorityStride+1), dstProj.Project.ID, p2.Reference.Number,
	); err != nil {
		t.Fatal(err)
	}
	planRebalance, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planRebalance: %v", err)
	}
	if planRebalance.Queue.ExistingActiveCount != 1 || !planRebalance.Queue.RebalanceRequired {
		t.Fatalf("expected existing_active_count=1 and rebalance_required=true, got %+v", planRebalance.Queue)
	}
	if planRebalance.PlanToken == planAfterClose.PlanToken {
		t.Fatalf("plan token must change when queue rebalance state / max priority changes")
	}

	// 3. Closing the high-priority tail pellet drops existing_active_count (1 -> 0) and clears rebalance_required,
	// producing a distinct token again.
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, p2.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	planAllClosed, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planAllClosed: %v", err)
	}
	if planAllClosed.Queue.ExistingActiveCount != 0 || planAllClosed.Queue.RebalanceRequired {
		t.Fatalf("expected existing_active_count=0 and rebalance_required=false, got %+v", planAllClosed.Queue)
	}
	if planAllClosed.PlanToken == planRebalance.PlanToken || planAllClosed.PlanToken == planAfterClose.PlanToken || planAllClosed.PlanToken == planOpen.PlanToken {
		t.Fatalf("plan token must reflect queue lifecycle transitions")
	}

	// 4. Reopening an unreferenced pellet changes existing_active_count (0 -> 1) and must invalidate token.
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, p1.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletReopen}); err != nil {
		t.Fatal(err)
	}
	planReopened, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("planReopened: %v", err)
	}
	if planReopened.Queue.ExistingActiveCount != 1 {
		t.Fatalf("expected existing_active_count=1 after reopen, got %+v", planReopened.Queue)
	}
	if planReopened.PlanToken == planAllClosed.PlanToken {
		t.Fatalf("plan token must change when unreferenced destination pellet is reopened")
	}
}

func TestImportPreviewRejectsExhaustedNumberAllocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 1, 0, 0, 0, time.UTC)

	makeSnap := func(count int) storage.TransferSnapshot {
		nextNum := int64(count + 1)
		pellets := make([]storage.TransferPellet, count)
		for i := range count {
			rank := int64(i + 1)
			pellets[i] = storage.TransferPellet{
				SourceNumber: int64(i + 1),
				Kind:         domain.PelletOrdinary,
				Title:        "Task",
				Status:       domain.PelletOpen,
				ActiveRank:   &rank,
				CreatedAt:    now,
				UpdatedAt:    now,
			}
		}
		return storage.TransferSnapshot{
			Digest: strings.Repeat("b", 64),
			Manifest: storage.TransferManifest{
				ExportUUID:       "11111111-1111-4111-8111-111111111112",
				FormatVersion:    storage.TransferFormatVersion,
				ExportedAt:       now,
				SourceCode:       "api",
				SelectionMode:    storage.TransferSelectionAll,
				NextPelletNumber: &nextNum,
			},
			Groups:  []storage.TransferGroup{{GroupKey: 1, Name: "empty"}},
			Pellets: pellets,
		}
	}

	destAt := func(nextNum int64) storage.ImportDestinationState {
		return storage.ImportDestinationState{
			DatabaseID:       "33333333-3333-4333-8333-333333333333",
			ProjectID:        1,
			ProjectCode:      "core",
			NextPelletNumber: nextNum,
		}
	}

	// 1. next_pellet_number = MaxInt64 + 1 incoming pellet must be rejected (would wrap counter negative).
	if _, err := BuildImportPlan(makeSnap(1), destAt(math.MaxInt64), storage.ImportOptions{}); domain.PublicError(err).Code != "pellet_number_exhausted" {
		t.Fatalf("MaxInt64 + 1 pellet err = %v, want pellet_number_exhausted", err)
	}

	// 2. next_pellet_number = MaxInt64 - 1 + 2 incoming pellets must be rejected.
	if _, err := BuildImportPlan(makeSnap(2), destAt(math.MaxInt64-1), storage.ImportOptions{}); domain.PublicError(err).Code != "pellet_number_exhausted" {
		t.Fatalf("MaxInt64-1 + 2 pellets err = %v, want pellet_number_exhausted", err)
	}

	// 3. Boundary success: next_pellet_number = MaxInt64 - 1 + 1 incoming pellet allocates MaxInt64-1 and ends at MaxInt64.
	planEdge, err := BuildImportPlan(makeSnap(1), destAt(math.MaxInt64-1), storage.ImportOptions{})
	if err != nil {
		t.Fatalf("MaxInt64-1 + 1 pellet unexpected err: %v", err)
	}
	if !planEdge.Applicable || planEdge.PlanToken == "" || planEdge.IDMap[0].DestinationNumber != math.MaxInt64-1 || planEdge.NextPelletNumberAfter != math.MaxInt64 {
		t.Fatalf("unexpected boundary plan: applicable=%v nextAfter=%d idMap=%+v", planEdge.Applicable, planEdge.NextPelletNumberAfter, planEdge.IDMap)
	}

	// 4. Boundary success: next_pellet_number = MaxInt64 + 0 incoming pellets (empty group only) needs no allocation.
	planZero, err := BuildImportPlan(makeSnap(0), destAt(math.MaxInt64), storage.ImportOptions{})
	if err != nil {
		t.Fatalf("MaxInt64 + 0 pellets unexpected err: %v", err)
	}
	if !planZero.Applicable || planZero.PlanToken == "" || planZero.NextPelletNumberAfter != math.MaxInt64 {
		t.Fatalf("unexpected zero-pellet boundary plan: applicable=%v nextAfter=%d", planZero.Applicable, planZero.NextPelletNumberAfter)
	}

	// 5. End-to-end against a real SQLite destination database with next_pellet_number = MaxInt64.
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")
	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "One pellet"}); err != nil {
		t.Fatal(err)
	}
	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "one.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	if _, err := dstPellets.db.ExecContext(ctx, `UPDATE projects SET next_pellet_number = ? WHERE project_id = ?`, int64(math.MaxInt64), dstProj.Project.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{}); domain.PublicError(err).Code != "pellet_number_exhausted" {
		t.Fatalf("real DB MaxInt64 + 1 pellet err = %v, want pellet_number_exhausted", err)
	}
}

func TestImportPreviewAdjacentLinksAndExtendedFilenameProtection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:       "First task",
		Description: "Links [api-1](docs/x.md)[api-2](docs/y.md), files api-1.code-workspace and api-2.mobileprovision, URL https://example.com/?q='api-1', path docs/(api-2).md, prose (api-1), api-2.",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title: "Second task",
	}); err != nil {
		t.Fatal(err)
	}
	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "adj.sqlite"))

	registerTestProject(t, dstDB, "core")
	plan, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if !plan.Applicable || plan.PlanToken == "" {
		t.Fatalf("expected applicable plan, conflicts=%+v", plan.Conflicts)
	}

	gotDesc := plan.PlannedPellets[0].RewrittenDesc
	wantDesc := "Links [core-1](docs/x.md)[core-2](docs/y.md), files api-1.code-workspace and api-2.mobileprovision, URL https://example.com/?q='api-1', path docs/(api-2).md, prose (core-1), core-2."
	if gotDesc != wantDesc {
		t.Fatalf("rewritten description =\n%q\nwant:\n%q", gotDesc, wantDesc)
	}
	if plan.Counts.TextReplacements != 4 || plan.Counts.TextSkippedProtected != 4 {
		t.Fatalf("unexpected text match counts: replacements=%d skipped_protected=%d", plan.Counts.TextReplacements, plan.Counts.TextSkippedProtected)
	}
}
