package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func applyImportToDB(
	t *testing.T,
	dbPath string,
	destCode string,
	snapshot storage.TransferSnapshot,
	options storage.ImportOptions,
	token string,
) (storage.ImportReceipt, error) {
	t.Helper()
	applier, err := OpenTransferApplier(context.Background(), dbPath)
	if err != nil {
		return storage.ImportReceipt{}, err
	}
	defer applier.Close()
	return applier.ApplyImport(context.Background(), storage.ExportProjectSelector{Code: destCode}, snapshot, options, token)
}

func assertQueryIntWithArgs(t *testing.T, db *sql.DB, query string, want int, args ...any) {
	t.Helper()
	var got int
	if err := db.QueryRow(query, args...).Scan(&got); err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	if got != want {
		t.Fatalf("query %q = %d, want %d", query, got, want)
	}
}

func assertDBIntegrityAndFTS(t *testing.T, dbPath string) {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, dbPath)
	if err != nil {
		t.Fatalf("open db for integrity check: %v", err)
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatalf("conn: %v", err)
	}
	defer conn.Close()
	if err := verifyForeignKeys(ctx, conn); err != nil {
		t.Fatalf("foreign key check failed: %v", err)
	}
	if err := verifyDatabaseIntegrity(ctx, conn); err != nil {
		t.Fatalf("integrity check failed: %v", err)
	}
	if err := verifyExternalContentFTSIndex(ctx, conn, "pellets_fts"); err != nil {
		t.Fatalf("pellets_fts integrity check failed: %v", err)
	}
}

func TestMigration29UpgradeAndTriggerInvariants(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v28.db")

	db28, err := openWithMigrations(ctx, path, migrations[:28])
	if err != nil {
		t.Fatalf("open v28: %v", err)
	}
	mustInsertProjectAndWorkspace(t, db28, 1, 1, "one", "one")
	mustInsertPellet(t, db28, 1, 1, "open", nil, intPtr(1024), nil)
	mustExec(t, db28, `UPDATE projects SET next_pellet_number = 5 WHERE project_id = 1;`)
	mustExec(t, db28, `INSERT INTO pellets_fts(rowid, title, description, external_id) SELECT rowid, title, description, external_id FROM pellets;`)
	if err := db28.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := Open(ctx, path)
	if err != nil {
		t.Fatalf("upgrade to v29: %v", err)
	}
	defer db.Close()
	assertPragmaInt(t, db, "user_version", LatestSchemaVersion)
	assertSchemaObjects(t, db)
	assertStrictTables(t, db)

	// 1. transfer_import_receipts enforces same digest per (project_id, export_uuid) and immutability.
	uuid1 := "11111111-1111-4111-8111-111111111111"
	dig1 := strings.Repeat("a", 64)
	dig2 := strings.Repeat("b", 64)
	if _, err := db.Exec(`INSERT INTO transfer_import_receipts(project_id, export_uuid, file_digest, plan_token, copy_again, options_json, receipt_json, imported_at)
		VALUES (1, ?, ?, 'imp_tok1', 0, '{}', '{}', 2460000)`, uuid1, dig1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO transfer_import_receipts(project_id, export_uuid, file_digest, plan_token, copy_again, options_json, receipt_json, imported_at)
		VALUES (1, ?, ?, 'imp_tok2', 1, '{}', '{}', 2460001)`, uuid1, dig2); err == nil {
		t.Fatal("expected trigger to reject different digest under same export UUID")
	}
	if _, err := db.Exec(`UPDATE transfer_import_receipts SET plan_token = 'imp_mutated' WHERE plan_token = 'imp_tok1'`); err == nil {
		t.Fatal("expected trigger to reject receipt mutation")
	}

	// 2. transfer_reserved_target_numbers rejects live pellet collisions and numbers >= next_pellet_number.
	if _, err := db.Exec(`INSERT INTO transfer_reserved_target_numbers(project_id, number) VALUES (1, 1)`); err == nil {
		t.Fatal("expected trigger to reject reserving a live pellet number")
	}
	if _, err := db.Exec(`INSERT INTO transfer_reserved_target_numbers(project_id, number) VALUES (1, 5)`); err == nil {
		t.Fatal("expected trigger to reject reserving number >= next_pellet_number")
	}
	mustExec(t, db, `INSERT INTO transfer_reserved_target_numbers(project_id, number) VALUES (1, 2)`)
	if _, err := db.Exec(`UPDATE transfer_reserved_target_numbers SET number = 3 WHERE project_id = 1 AND number = 2`); err == nil {
		t.Fatal("expected trigger to reject mutating reserved target number")
	}
	if _, err := db.Exec(`INSERT INTO pellets(project_id, number, title, status, priority, created_at, updated_at) VALUES (1, 2, 'collide', 'open', 2048, 2460000, 2460000)`); err == nil {
		t.Fatal("expected trigger to reject inserting live pellet at reserved number")
	}
	if _, err := db.Exec(`UPDATE pellets SET number = 2 WHERE project_id = 1 AND number = 1`); err == nil {
		t.Fatal("expected trigger to reject updating pellet number to reserved number")
	}

	// 3. review_checkpoint_target_kind allows reserved number 2, but STILL rejects unreserved missing number 3 and non-ordinary checkpoint target 4!
	mustExec(t, db, `INSERT INTO pellets(project_id, number, title, kind, status, priority, created_at, updated_at) VALUES (1, 4, 'cp', 'review_checkpoint', 'open', 2048, 2460000, 2460000)`)
	mustExec(t, db, `INSERT INTO review_checkpoint_targets(project_id, checkpoint_number, target_number, ordinal, selected_reference, title, description) VALUES (1, 4, 2, 0, 'one-2', 'purged snapshot', '')`)
	if _, err := db.Exec(`INSERT INTO review_checkpoint_targets(project_id, checkpoint_number, target_number, ordinal, selected_reference, title, description) VALUES (1, 4, 3, 1, 'one-3', 'unreserved', '')`); err == nil {
		t.Fatal("expected trigger to reject unreserved missing review target")
	}

	// 4. review_checkpoint_removal_kind still rejects arbitrary maybe_later removal without the exact tail sentinel.
	mustExec(t, db, `INSERT INTO pellets(project_id, number, title, kind, status, priority, created_at, updated_at) VALUES (1, 3, 'deferred cp', 'review_checkpoint', 'maybe_later', NULL, 2460000, 2460000)`)
	if _, err := db.Exec(`INSERT INTO review_checkpoint_removals(project_id, checkpoint_number, previous_number, next_number, original_priority, removed_at) VALUES (1, 3, 1, NULL, 1024, 2460000)`); err == nil {
		t.Fatal("expected trigger to reject maybe_later removal with non-sentinel anchors")
	}
	if _, err := db.Exec(`INSERT INTO review_checkpoint_removals(project_id, checkpoint_number, previous_number, next_number, original_priority, removed_at) VALUES (1, 3, NULL, NULL, ?, 2460000)`, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
}

func TestApplyImportWholeProjectPurgedHighestNumberAndEmptyGroup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDefaultDB := filepath.Join(dir, "dst-default.db")
	dstPreserveDB := filepath.Join(dir, "dst-preserve.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	srcGroups := openTestGroupRepo(t, srcDB)

	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "empty-notes", "Empty group referencing api-1.\n"); err != nil {
		t.Fatal(err)
	}
	p1, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Surviving task"})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Purged highest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProj, p2.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.PurgeClosedPellets(ctx, srcProj.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = p1

	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "whole.sqlite"))
	if snap.Manifest.NextPelletNumber == nil || *snap.Manifest.NextPelletNumber != 3 {
		t.Fatalf("expected source next_pellet_number=3, got %v", snap.Manifest.NextPelletNumber)
	}

	// 1. Default copy into destination with existing pellet core-1 (next=2).
	dstDefProj := registerTestProject(t, dstDefaultDB, "core")
	dstDefPellets := openTestPelletRepo(t, dstDefaultDB)
	dstDefGroups := openTestGroupRepo(t, dstDefaultDB)
	if _, err := dstDefPellets.CreatePellet(ctx, dstDefProj, storage.NewPellet{Title: "Existing core-1"}); err != nil {
		t.Fatal(err)
	}
	defPlan, err := planImportFromDB(t, dstDefaultDB, "core", snap, storage.ImportOptions{})
	if err != nil || !defPlan.Applicable {
		t.Fatalf("default plan: %+v %v", defPlan, err)
	}
	defReceipt, err := applyImportToDB(t, dstDefaultDB, "core", snap, storage.ImportOptions{}, defPlan.PlanToken)
	if err != nil {
		t.Fatalf("default apply: %v", err)
	}
	if defReceipt.Replayed || defReceipt.NextPelletNumberBefore != 2 || defReceipt.NextPelletNumberAfter != 3 {
		t.Fatalf("unexpected default receipt: %+v", defReceipt)
	}
	// Verify empty group was created at revision 1 with rewritten context.
	defGroups, err := dstDefGroups.ListGroups(ctx, dstDefProj.Project)
	if err != nil || len(defGroups) != 1 || defGroups[0].Name != "empty-notes" || defGroups[0].Revision != 1 {
		t.Fatalf("unexpected default groups: %+v %v", defGroups, err)
	}
	defGroupDetail, err := dstDefGroups.ReadGroup(ctx, dstDefProj.Project, defGroups[0].ID)
	if err != nil || defGroupDetail.Context != "Empty group referencing core-2.\n" {
		t.Fatalf("unexpected rewritten empty group context: %q %v", defGroupDetail.Context, err)
	}
	// Next allocation in default mode must be core-3.
	nextDef, err := dstDefPellets.CreatePellet(ctx, dstDefProj, storage.NewPellet{Title: "After default import"})
	if err != nil || nextDef.Reference.String() != "core-3" {
		t.Fatalf("expected core-3 after default import, got %+v %v", nextDef.Reference, err)
	}
	assertDBIntegrityAndFTS(t, dstDefaultDB)

	// 2. --preserve-numbers into empty destination (next=1, 0 groups).
	dstPresProj := registerTestProject(t, dstPreserveDB, "dst")
	dstPresPellets := openTestPelletRepo(t, dstPreserveDB)
	dstPresGroups := openTestGroupRepo(t, dstPreserveDB)
	presOpts := storage.ImportOptions{PreserveNumbers: true}
	presPlan, err := planImportFromDB(t, dstPreserveDB, "dst", snap, presOpts)
	if err != nil || !presPlan.Applicable {
		t.Fatalf("preserve plan: %+v %v", presPlan, err)
	}
	presReceipt, err := applyImportToDB(t, dstPreserveDB, "dst", snap, presOpts, presPlan.PlanToken)
	if err != nil {
		t.Fatalf("preserve apply: %v", err)
	}
	if presReceipt.NextPelletNumberBefore != 1 || presReceipt.NextPelletNumberAfter != 3 {
		t.Fatalf("expected next_pellet_number 1->3 preserving purged gap, got %+v", presReceipt)
	}
	presGroups, err := dstPresGroups.ListGroups(ctx, dstPresProj.Project)
	if err != nil || len(presGroups) != 1 || presGroups[0].Name != "empty-notes" || presGroups[0].Revision != 1 {
		t.Fatalf("unexpected preserve groups: %+v %v", presGroups, err)
	}
	presGroupDetail, err := dstPresGroups.ReadGroup(ctx, dstPresProj.Project, presGroups[0].ID)
	if err != nil || presGroupDetail.Context != "Empty group referencing dst-1.\n" {
		t.Fatalf("unexpected preserve group context: %q %v", presGroupDetail.Context, err)
	}
	// Next allocation in preserve mode must be dst-3 (skipping purged gap #2!).
	nextPres, err := dstPresPellets.CreatePellet(ctx, dstPresProj, storage.NewPellet{Title: "After preserve import"})
	if err != nil || nextPres.Reference.String() != "dst-3" {
		t.Fatalf("expected dst-3 after preserve import, got %+v %v", nextPres.Reference, err)
	}
	assertDBIntegrityAndFTS(t, dstPreserveDB)
}

func TestApplyImportOverlappingSelectorsAndSameProjectCopy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "same.db")
	dstDB := filepath.Join(dir, "other.db")

	proj := registerTestProject(t, dbPath, "api")
	projectDB, err := OpenProjectDatabase(ctx, dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer projectDB.Close()
	if _, err := projectDB.RenameProject(ctx, storage.ProjectRenameRequest{ProjectID: proj.Project.ID, NewCode: "svc"}); err != nil {
		t.Fatal(err)
	}
	proj.Project.Code = "svc"
	if _, err := projectDB.RenameProject(ctx, storage.ProjectRenameRequest{ProjectID: proj.Project.ID, NewCode: "api"}); err != nil {
		t.Fatal(err)
	}
	proj.Project.Code = "api"

	pellets := openTestPelletRepo(t, dbPath)
	groups := openTestGroupRepo(t, dbPath)
	if _, err := groups.CreateGroupWithContext(ctx, proj.Project, "alpha", "Alpha context mentions api-1 and svc-2.\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := groups.CreateGroupWithContext(ctx, proj.Project, "beta", "Beta full context.\n"); err != nil {
		t.Fatal(err)
	}

	gAlpha := "alpha"
	gBeta := "beta"
	// api-1 mentions api-2, svc-2, and api-5 (which will be the newly allocated output ID on same-project copy!).
	p1, err := pellets.CreatePellet(ctx, proj, storage.NewPellet{
		Title:       "First references svc-2",
		Description: "Depends on api-2, alias svc-1, code `pl show api-2`, url https://example.com/api-2, path docs/api-1.md, and future api-5.",
		Group:       &gAlpha,
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := pellets.CreatePellet(ctx, proj, storage.NewPellet{
		Title:       "Second references api-1",
		Description: "Cycle back to svc-1 and [api-1](docs/api-1.md).",
		Group:       &gAlpha,
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, err := pellets.CreatePellet(ctx, proj, storage.NewPellet{
		Title:       "Beta selected",
		Description: "In beta.",
		Group:       &gBeta,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Unselected sibling in beta!
	if _, err := pellets.CreatePellet(ctx, proj, storage.NewPellet{
		Title: "Beta unselected sibling",
		Group: &gBeta,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. Combine overlapping selectors: --group alpha --pellet api-1 --pellet api-3
	// Export into another project -> verify 1 copy per pellet, full group context for both groups, and NO unselected sibling!
	overlapSnap := exportProjectToFile(t, dbPath, "api", storage.ExportSelection{
		Groups: []string{"alpha"},
		Pellets: []domain.PelletReference{
			p1.Reference,
			p3.Reference,
		},
	}, filepath.Join(dir, "overlap.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	dstGroups := openTestGroupRepo(t, dstDB)
	overlapOpts := storage.ImportOptions{KeepUnmapped: true}
	overlapPlan, err := planImportFromDB(t, dstDB, "core", overlapSnap, overlapOpts)
	if err != nil || !overlapPlan.Applicable {
		t.Fatalf("overlap plan: %+v %v", overlapPlan, err)
	}
	if _, err := applyImportToDB(t, dstDB, "core", overlapSnap, overlapOpts, overlapPlan.PlanToken); err != nil {
		t.Fatalf("overlap apply: %v", err)
	}
	dstAll, err := dstPellets.ListPellets(ctx, dstProj, storage.PelletListOptions{All: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(dstAll) != 3 {
		t.Fatalf("expected exactly 3 imported pellets (no duplicate api-1, no unselected sibling api-4), got %d: %+v", len(dstAll), dstAll)
	}
	listedGroups, err := dstGroups.ListGroups(ctx, dstProj.Project)
	if err != nil || len(listedGroups) != 2 {
		t.Fatalf("expected 2 groups (alpha, beta), got %+v %v", listedGroups, err)
	}
	for _, g := range listedGroups {
		detail, err := dstGroups.ReadGroup(ctx, dstProj.Project, g.ID)
		if err != nil {
			t.Fatal(err)
		}
		if g.Name == "beta" && detail.Context != "Beta full context.\n" {
			t.Fatalf("expected full beta context, got %q", detail.Context)
		}
	}
	assertDBIntegrityAndFTS(t, dstDB)

	// 2. Copy within the SAME project ("api") where output ID api-5 occurs in api-1's original text!
	// api-1 -> api-5, api-2 -> api-6, api-3 -> api-7.
	sameOpts := storage.ImportOptions{
		RenameGroups: []storage.ImportGroupRule{
			{Source: "alpha", Target: "alpha-copy"},
			{Source: "beta", Target: "beta-copy"},
		},
		KeepUnmapped: true,
	}
	samePlan, err := planImportFromDB(t, dbPath, "api", overlapSnap, sameOpts)
	if err != nil || !samePlan.Applicable {
		t.Fatalf("same-project plan: %+v %v", samePlan, err)
	}
	if len(samePlan.OmittedReferences) != 1 || !samePlan.OmittedReferences[0].MatchesNewAllocation {
		t.Fatalf("expected omitted api-5 to flag MatchesNewAllocation, got %+v", samePlan.OmittedReferences)
	}
	if _, err := applyImportToDB(t, dbPath, "api", overlapSnap, sameOpts, samePlan.PlanToken); err != nil {
		t.Fatalf("same-project apply: %v", err)
	}

	// Originals api-1 and api-2 MUST be completely unchanged!
	orig1, err := pellets.ReadPellet(ctx, proj, p1.Reference)
	if err != nil || orig1.Description != p1.Description || orig1.Title != p1.Title {
		t.Fatalf("original api-1 was modified: %+v %v", orig1, err)
	}
	orig2, err := pellets.ReadPellet(ctx, proj, p2.Reference)
	if err != nil || orig2.Description != p2.Description {
		t.Fatalf("original api-2 was modified: %+v %v", orig2, err)
	}

	// Copies api-5 and api-6 MUST show simultaneous single-pass replacement with URL/path preserved!
	copy1, err := pellets.ReadPellet(ctx, proj, domain.PelletReference{ProjectCode: "api", Number: 5})
	if err != nil {
		t.Fatal(err)
	}
	wantDesc1 := "Depends on api-6, alias api-5, code `pl show api-6`, url https://example.com/api-2, path docs/api-1.md, and future api-5."
	if copy1.Title != "First references api-6" || copy1.Description != wantDesc1 {
		t.Fatalf("unexpected copy1:\ntitle=%q\ndesc =%q\nwant =%q", copy1.Title, copy1.Description, wantDesc1)
	}
	copy2, err := pellets.ReadPellet(ctx, proj, domain.PelletReference{ProjectCode: "api", Number: 6})
	if err != nil {
		t.Fatal(err)
	}
	wantDesc2 := "Cycle back to api-5 and [api-5](docs/api-1.md)."
	if copy2.Title != "Second references api-5" || copy2.Description != wantDesc2 {
		t.Fatalf("unexpected copy2:\ntitle=%q\ndesc =%q\nwant =%q", copy2.Title, copy2.Description, wantDesc2)
	}
	assertDBIntegrityAndFTS(t, dbPath)
}

func TestApplyImportGroupConflictResolutionAndStalePlanRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	srcGroups := openTestGroupRepo(t, srcDB)
	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "parser", "Source parser context.\n"); err != nil {
		t.Fatal(err)
	}
	gName := "parser"
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Source task", Group: &gName}); err != nil {
		t.Fatal(err)
	}

	snap1 := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp1.sqlite"))
	snap2 := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp2.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	dstGroups := openTestGroupRepo(t, dstDB)
	existingGroup, err := dstGroups.CreateGroupWithContext(ctx, dstProj.Project, "parser", "Original destination context.\n")
	if err != nil {
		t.Fatal(err)
	}

	// Way 1: --rename-group parser parser-v2 commits a new group at rev 1 without touching existing parser.
	renameOpts := storage.ImportOptions{RenameGroups: []storage.ImportGroupRule{{Source: "parser", Target: "parser-v2"}}}
	renamePlan, err := planImportFromDB(t, dstDB, "core", snap1, renameOpts)
	if err != nil || !renamePlan.Applicable {
		t.Fatalf("rename plan: %+v %v", renamePlan, err)
	}
	renameReceipt, err := applyImportToDB(t, dstDB, "core", snap1, renameOpts, renamePlan.PlanToken)
	if err != nil {
		t.Fatalf("rename apply: %v", err)
	}
	if len(renameReceipt.Groups) != 1 || renameReceipt.Groups[0].DestinationGroupID == nil || *renameReceipt.Groups[0].DestinationGroupID == existingGroup.ID {
		t.Fatalf("expected distinct created group ID: %+v", renameReceipt.Groups)
	}

	// Way 2: --use-group parser parser -> edit destination group context after preview -> apply MUST reject stale plan!
	useOpts := storage.ImportOptions{UseGroups: []storage.ImportGroupRule{{Source: "parser", Target: "parser"}}}
	stalePlan, err := planImportFromDB(t, dstDB, "core", snap2, useOpts)
	if err != nil || !stalePlan.Applicable {
		t.Fatalf("use plan: %+v %v", stalePlan, err)
	}

	// Mutate existing parser group context (revision 1 -> 2) before apply!
	updatedGroup, err := dstGroups.EditGroupContext(ctx, dstProj.Project, existingGroup.ID, existingGroup.Revision, "Updated destination context.\n")
	if err != nil || updatedGroup.Revision != 2 {
		t.Fatalf("update group context: %+v %v", updatedGroup, err)
	}

	if _, err := applyImportToDB(t, dstDB, "core", snap2, useOpts, stalePlan.PlanToken); domain.PublicError(err).Code != "stale_import_plan" {
		t.Fatalf("expected stale_import_plan after group context change, got %v", err)
	}
	// Verify zero pellets were inserted by the rejected stale apply.
	allAfterStale, err := dstPellets.ListPellets(ctx, dstProj, storage.PelletListOptions{All: true})
	if err != nil || len(allAfterStale) != 1 {
		t.Fatalf("expected still 1 pellet after stale rejection, got %d (%v)", len(allAfterStale), err)
	}

	// Re-preview after the context edit -> apply succeeds and keeps existing group's rev 2 context!
	freshPlan, err := planImportFromDB(t, dstDB, "core", snap2, useOpts)
	if err != nil || !freshPlan.Applicable || freshPlan.PlanToken == stalePlan.PlanToken {
		t.Fatalf("expected fresh token after group update: stale=%s fresh=%+v err=%v", stalePlan.PlanToken, freshPlan, err)
	}
	useReceipt, err := applyImportToDB(t, dstDB, "core", snap2, useOpts, freshPlan.PlanToken)
	if err != nil {
		t.Fatalf("fresh use-group apply: %v", err)
	}
	if len(useReceipt.Groups) != 1 || useReceipt.Groups[0].DestinationGroupID == nil || *useReceipt.Groups[0].DestinationGroupID != existingGroup.ID {
		t.Fatalf("expected reused group ID %d, got %+v", existingGroup.ID, useReceipt.Groups)
	}
	stillGroup, err := dstGroups.ReadGroup(ctx, dstProj.Project, existingGroup.ID)
	if err != nil || stillGroup.Revision != 2 || stillGroup.Context != "Updated destination context.\n" {
		t.Fatalf("existing group modified unexpectedly: %+v %v", stillGroup, err)
	}
	importedMember, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 2})
	if err != nil || importedMember.Group == nil || *importedMember.Group != "parser" {
		t.Fatalf("imported member not attached to parser group: %+v %v", importedMember, err)
	}
	assertDBIntegrityAndFTS(t, dstDB)
}

func TestApplyImportLifecycleCheckpointsMissingTargetsRemovedReviewAndRebalance(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	srcWeb := &WebWriter{db: srcPellets.db}

	extID := "github:acme/repo#42"
	modelPref := "gpt-test"
	effortPref := "high"

	// api-1: closed target that will later be PURGED (missing target!)
	pPurged, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Purged target snapshot"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProj, pPurged.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}

	// api-2: closed surviving target with full portable metadata
	pClosed, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:           "Closed searchable target",
		Description:     "UniqueClosedKeyword for FTS",
		ExternalID:      &extID,
		Model:           &modelPref,
		ReasoningEffort: &effortPref,
	})
	if err != nil {
		t.Fatal(err)
	}
	closedRes, err := srcPellets.TransitionPellet(ctx, srcProj, pClosed.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose})
	if err != nil {
		t.Fatal(err)
	}
	pClosed = closedRes.Pellet

	// api-3: claimed (in_progress) ordinary pellet
	pClaimed, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:       "Claimed work",
		Description: "UniqueClaimedKeyword references api-2",
	})
	if err != nil {
		t.Fatal(err)
	}
	claimedRes, err := srcPellets.TransitionPellet(ctx, srcProj, pClaimed.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart})
	if err != nil {
		t.Fatal(err)
	}
	pClaimed = claimedRes.Pellet

	// api-4: deferred (maybe_later) ordinary pellet
	pDeferred, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:       "Deferred work",
		Description: "UniqueDeferredKeyword",
		Status:      domain.PelletMaybeLater,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = pDeferred

	// api-5: open review checkpoint targeting [api-1 (will purge), api-2 (closed)] -> READY!
	cpReady, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Ready review with purged target",
		ReviewTargets: []domain.PelletReference{pPurged.Reference, pClosed.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}

	// api-6: open review checkpoint overlapping on api-2 plus api-3 (claimed -> open) -> NOT READY!
	cpWaiting, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Overlapping waiting review",
		ReviewTargets: []domain.PelletReference{pClosed.Reference, pClaimed.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}

	// api-7: removed review checkpoint targeting [api-2] -> preserved as removed, restores at queue tail!
	cpRemoved, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Removed review",
		ReviewTargets: []domain.PelletReference{pClosed.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcWeb.RemoveWebCheckpoint(ctx, srcProj.Project, cpRemoved.Reference, storage.PelletVersion(cpRemoved)); err != nil {
		t.Fatal(err)
	}
	_ = cpReady
	_ = cpWaiting

	// Purge ONLY api-1 (closed) while keeping api-2 closed!
	if _, err := srcPellets.db.Exec(`DELETE FROM pellets WHERE project_id = ? AND number = ?`, srcProj.Project.ID, pPurged.Reference.Number); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.db.Exec(`INSERT INTO pellets_fts(pellets_fts) VALUES ('rebuild')`); err != nil {
		t.Fatal(err)
	}

	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "lifecycle.sqlite"))

	// Seed destination with 2 existing active pellets whose priorities sit near MaxInt64 to force queue compaction/rebalance!
	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	dstWeb := &WebWriter{db: dstPellets.db}
	e1, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Existing first"})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Existing second"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dstPellets.db.Exec(`UPDATE pellets SET priority = ? WHERE project_id = ? AND number = ?`, int64(math.MaxInt64-2000), dstProj.Project.ID, e1.Reference.Number); err != nil {
		t.Fatal(err)
	}
	if _, err := dstPellets.db.Exec(`UPDATE pellets SET priority = ? WHERE project_id = ? AND number = ?`, int64(math.MaxInt64-500), dstProj.Project.ID, e2.Reference.Number); err != nil {
		t.Fatal(err)
	}

	plan, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil || !plan.Applicable {
		t.Fatalf("lifecycle plan: %+v %v", plan, err)
	}
	if !plan.Queue.RebalanceRequired {
		t.Fatalf("expected RebalanceRequired=true near MaxInt64, got %+v", plan.Queue)
	}
	if len(plan.Reservations) != 1 || plan.Reservations[0].SourceID != "api-1" || plan.Reservations[0].DestinationID != "core-3" {
		t.Fatalf("expected core-3 reservation for purged api-1, got %+v", plan.Reservations)
	}

	beforeApply := time.Now().UTC().Add(-2 * time.Second)
	receipt, err := applyImportToDB(t, dstDB, "core", snap, storage.ImportOptions{}, plan.PlanToken)
	if err != nil {
		t.Fatalf("lifecycle apply: %v", err)
	}
	if len(receipt.Reservations) != 1 || receipt.Reservations[0].DestinationID != "core-3" {
		t.Fatalf("receipt missing reservation: %+v", receipt.Reservations)
	}

	// Verify reserved number core-3 has NO live pellet!
	if _, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 3}); domain.PublicError(err).Code != "pellet_not_found" {
		t.Fatalf("expected core-3 to remain missing (pellet_not_found), got %v", err)
	}

	// Verify queue order: existing [core-1, core-2] stay first, followed by imported
	// active pellets in source priority order: [core-5 (api-3), core-8 (api-6, placed
	// immediately after its active target api-3), core-7 (api-5, placed at tail)].
	// This verifies priorities are assigned independently of pellet numbers.
	active, err := dstPellets.ListPellets(ctx, dstProj, storage.PelletListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	gotActiveIDs := make([]string, len(active))
	for i, p := range active {
		gotActiveIDs[i] = p.Reference.String()
		if p.Workspace != nil {
			t.Fatalf("imported/existing active pellet %s unexpectedly owned: %+v", p.Reference, p.Workspace)
		}
		if p.Status != domain.PelletOpen {
			t.Fatalf("expected open status for %s, got %s", p.Reference, p.Status)
		}
	}
	wantActiveIDs := []string{"core-1", "core-2", "core-5", "core-8", "core-7"}
	if !reflect.DeepEqual(gotActiveIDs, wantActiveIDs) {
		t.Fatalf("active queue order = %v, want %v", gotActiveIDs, wantActiveIDs)
	}

	// Verify closed pellet core-4 retains metadata and timestamps.
	closedCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 4})
	if err != nil {
		t.Fatal(err)
	}
	if closedCopy.Status != domain.PelletClosed || closedCopy.CompletedAt == nil ||
		closedCopy.ExternalID == nil || *closedCopy.ExternalID != extID ||
		closedCopy.Model == nil || *closedCopy.Model != modelPref ||
		closedCopy.ReasoningEffort == nil || *closedCopy.ReasoningEffort != effortPref ||
		closedCopy.ImplementationRevision != 1 ||
		closedCopy.UpdatedAt.Before(beforeApply) {
		t.Fatalf("unexpected closed copy metadata: %+v", closedCopy)
	}

	// Verify claimed copy core-5 has rewritten description, cleared ownership, implementation_revision = 1.
	claimedCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 5})
	if err != nil {
		t.Fatal(err)
	}
	if claimedCopy.Status != domain.PelletOpen || claimedCopy.Workspace != nil || claimedCopy.ImplementationRevision != 1 ||
		claimedCopy.Description != "UniqueClaimedKeyword references core-4" {
		t.Fatalf("unexpected claimed copy: %+v", claimedCopy)
	}

	// Verify deferred copy core-6 stays maybe_later with nil priority.
	deferredCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 6})
	if err != nil || deferredCopy.Status != domain.PelletMaybeLater || deferredCopy.Priority != nil {
		t.Fatalf("unexpected deferred copy: %+v %v", deferredCopy, err)
	}

	// Verify ready checkpoint core-7 has [core-3 (target_missing), core-4 (ready)], Ready=true, and is claimable!
	cpReadyCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 7})
	if err != nil || cpReadyCopy.Checkpoint == nil || !cpReadyCopy.Checkpoint.Ready || len(cpReadyCopy.Checkpoint.Targets) != 2 ||
		cpReadyCopy.Checkpoint.Targets[0].Reference != "core-3" || cpReadyCopy.Checkpoint.Targets[0].Reason != "target_missing" ||
		cpReadyCopy.Checkpoint.Targets[1].Reference != "core-4" || cpReadyCopy.Checkpoint.Targets[1].Reason != "ready" {
		t.Fatalf("unexpected ready checkpoint copy: %+v %v", cpReadyCopy, err)
	}
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, cpReadyCopy.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart}); err != nil {
		t.Fatalf("expected ready checkpoint core-7 to be claimable, got %v", err)
	}
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, cpReadyCopy.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletRelease}); err != nil {
		t.Fatal(err)
	}

	// Verify waiting checkpoint core-8 is NOT ready until core-5 closes!
	cpWaitingCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 8})
	if err != nil || cpWaitingCopy.Checkpoint == nil || cpWaitingCopy.Checkpoint.Ready {
		t.Fatalf("expected waiting checkpoint core-8 not ready: %+v %v", cpWaitingCopy, err)
	}
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, cpWaitingCopy.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart}); domain.PublicError(err).Code != "review_checkpoint_not_ready" {
		t.Fatalf("expected review_checkpoint_not_ready for core-8, got %v", err)
	}

	// Verify removed review core-9 preserves removal state, implementation_revision=1, 0 scope history, and restores at queue tail!
	cpRemovedCopy, err := dstPellets.ReadPellet(ctx, dstProj, domain.PelletReference{ProjectCode: "core", Number: 9})
	if err != nil || cpRemovedCopy.Status != domain.PelletMaybeLater || cpRemovedCopy.ImplementationRevision != 1 ||
		cpRemovedCopy.Checkpoint == nil || !cpRemovedCopy.Checkpoint.Removed {
		t.Fatalf("unexpected removed review copy: %+v %v", cpRemovedCopy, err)
	}
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM review_checkpoint_scope_history WHERE project_id = ?`, 0, dstProj.Project.ID)
	restored, err := dstWeb.RestoreWebCheckpoint(ctx, dstProj.Project, cpRemovedCopy.Reference, storage.PelletVersion(cpRemovedCopy))
	if err != nil || restored.Status != domain.PelletOpen || restored.Checkpoint.Removed {
		t.Fatalf("restore imported removed review failed: %+v %v", restored, err)
	}
	afterRestore, err := dstPellets.ListPellets(ctx, dstProj, storage.PelletListOptions{})
	if err != nil || len(afterRestore) == 0 || afterRestore[len(afterRestore)-1].Reference != cpRemovedCopy.Reference {
		t.Fatalf("expected restored removed review core-9 at queue tail, got %+v %v", afterRestore, err)
	}

	// Verify FTS search finds closed, open, and deferred imported pellets!
	for _, tc := range []struct {
		query  string
		wantID string
	}{
		{"UniqueClosedKeyword", "core-4"},
		{"UniqueClaimedKeyword", "core-5"},
		{"UniqueDeferredKeyword", "core-6"},
	} {
		hits, err := dstPellets.SearchPellets(ctx, dstProj, storage.PelletSearchOptions{Query: tc.query})
		if err != nil || len(hits) != 1 || hits[0].Reference.String() != tc.wantID {
			t.Fatalf("search %q: got %+v err=%v, want %s", tc.query, hits, err, tc.wantID)
		}
	}

	// Closing core-5 makes overlapping review core-8 ready!
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, claimedCopy.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	cpWaitingNow, err := dstPellets.ReadPellet(ctx, dstProj, cpWaitingCopy.Reference)
	if err != nil || cpWaitingNow.Checkpoint == nil || !cpWaitingNow.Checkpoint.Ready {
		t.Fatalf("expected core-8 ready after closing core-5, got %+v %v", cpWaitingNow, err)
	}

	// Re-exporting destination preserves the missing target core-3 cleanly!
	reExportSnap := exportProjectToFile(t, dstDB, "core", storage.ExportSelection{All: true}, filepath.Join(dir, "reexport.sqlite"))
	foundMissing := false
	for _, tgt := range reExportSnap.Targets {
		if tgt.CheckpointNumber == 7 && tgt.TargetNumber == 3 && tgt.TargetMissing {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("expected re-exported destination to preserve missing target core-3 on core-7, got %+v", reExportSnap.Targets)
	}

	assertDBIntegrityAndFTS(t, dstDB)
}

func TestApplyImportRollbackOnInjectedFailureAfterNumberAllocation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	srcGroups := openTestGroupRepo(t, srcDB)
	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "g1", "Group 1 context.\n"); err != nil {
		t.Fatal(err)
	}
	gName := "g1"
	p1, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{Title: "Rollback target", Group: &gName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.TransitionPellet(ctx, srcProj, p1.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Kind:          domain.PelletReviewCheckpoint,
		Title:         "Rollback review",
		ReviewTargets: []domain.PelletReference{p1.Reference},
	}); err != nil {
		t.Fatal(err)
	}
	snap := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "rb.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstPellets := openTestPelletRepo(t, dstDB)
	if _, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Existing core-1"}); err != nil {
		t.Fatal(err)
	}

	plan, err := planImportFromDB(t, dstDB, "core", snap, storage.ImportOptions{})
	if err != nil || !plan.Applicable {
		t.Fatalf("plan: %+v %v", plan, err)
	}

	// Inject a failure AFTER next_pellet_number has been updated inside BEGIN IMMEDIATE!
	applier, err := OpenTransferApplier(ctx, dstDB)
	if err != nil {
		t.Fatal(err)
	}
	defer applier.Close()
	injected := errors.New("simulated crash after number allocation")
	applier.afterNumberAllocationHook = func(ctx context.Context, conn *sql.Conn) error {
		// Verify next_pellet_number WAS already incremented inside the open transaction.
		var nextNum int64
		if err := conn.QueryRowContext(ctx, `SELECT next_pellet_number FROM projects WHERE project_id = ?`, dstProj.Project.ID).Scan(&nextNum); err != nil {
			return err
		}
		if nextNum != plan.NextPelletNumberAfter {
			return fmt.Errorf("expected next_pellet_number=%d inside tx, got %d", plan.NextPelletNumberAfter, nextNum)
		}
		return injected
	}

	if _, err := applier.ApplyImport(ctx, storage.ExportProjectSelector{Code: "core"}, snap, storage.ImportOptions{}, plan.PlanToken); !errors.Is(err, injected) {
		t.Fatalf("expected injected error, got %v", err)
	}

	// Verify ZERO rows, ZERO FTS changes, ZERO receipts, and ZERO consumed numbers!
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT next_pellet_number FROM projects WHERE project_id = ?`, 2, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM pellets WHERE project_id = ?`, 1, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM groups WHERE project_id = ?`, 0, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM review_checkpoint_targets WHERE project_id = ?`, 0, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM transfer_reserved_target_numbers WHERE project_id = ?`, 0, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM transfer_import_receipts WHERE project_id = ?`, 0, dstProj.Project.ID)
	assertQueryInt(t, dstPellets.db, `SELECT COUNT(*) FROM pellets_fts WHERE pellets_fts MATCH 'Rollback'`, 0)
	assertDBIntegrityAndFTS(t, dstDB)

	// Malformed snapshot (incomplete review scope) is also rejected without touching DB.
	badSnap := snap
	badSnap.Pellets = append([]storage.TransferPellet(nil), snap.Pellets[1:]...) // drop surviving target p1!
	applier.afterNumberAllocationHook = nil
	if _, err := applier.ApplyImport(ctx, storage.ExportProjectSelector{Code: "core"}, badSnap, storage.ImportOptions{}, plan.PlanToken); domain.PublicError(err).Code != "invalid_transfer_file" {
		t.Fatalf("expected invalid_transfer_file for incomplete scope, got %v", err)
	}
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT next_pellet_number FROM projects WHERE project_id = ?`, 2, dstProj.Project.ID)
}

func TestApplyImportConcurrencyLostResponseReplayAlteredUUIDAndCopyAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	srcProj := registerTestProject(t, srcDB, "api")
	srcPellets := openTestPelletRepo(t, srcDB)
	srcGroups := openTestGroupRepo(t, srcDB)
	if _, err := srcGroups.CreateGroupWithContext(ctx, srcProj.Project, "shared", "Shared context.\n"); err != nil {
		t.Fatal(err)
	}
	gShared := "shared"
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title:       "Work A",
		Description: "See omitted api-99.",
		Group:       &gShared,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := srcPellets.CreatePellet(ctx, srcProj, storage.NewPellet{
		Title: "Work B",
		Group: &gShared,
	}); err != nil {
		t.Fatal(err)
	}

	snap1 := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp1.sqlite"))
	snapOther := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp2.sqlite"))

	dstProj := registerTestProject(t, dstDB, "core")
	dstProj2 := registerTestProject(t, dstDB, "beta")
	dstPellets := openTestPelletRepo(t, dstDB)
	existingTarget, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Existing background"})
	if err != nil {
		t.Fatal(err)
	}

	opts := storage.ImportOptions{
		MapRefs: []storage.ImportRefRule{
			{Old: domain.PelletReference{ProjectCode: "api", Number: 99}, Existing: existingTarget.Reference},
		},
	}
	plan1, err := planImportFromDB(t, dstDB, "core", snap1, opts)
	if err != nil || !plan1.Applicable {
		t.Fatalf("plan1: %+v %v", plan1, err)
	}

	// 1. Race 4 concurrent applies with the SAME valid token!
	const workers = 4
	startGate := make(chan struct{})
	receipts := make([]storage.ImportReceipt, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			receipts[idx], errs[idx] = applyImportToDB(t, dstDB, "core", snap1, opts, plan1.PlanToken)
		}(i)
	}
	close(startGate)
	wg.Wait()

	freshCount := 0
	replayCount := 0
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d failed: %v", i, errs[i])
		}
		if receipts[i].Replayed {
			replayCount++
		} else {
			freshCount++
		}
		if !reflect.DeepEqual(receipts[i].IDMap, receipts[0].IDMap) {
			t.Fatalf("worker %d IDMap mismatch: %+v vs %+v", i, receipts[i].IDMap, receipts[0].IDMap)
		}
	}
	if freshCount != 1 || replayCount != workers-1 {
		t.Fatalf("expected 1 fresh and %d replays, got fresh=%d replay=%d", workers-1, freshCount, replayCount)
	}
	// Exactly one committed copy (1 existing + 2 imported = 3 pellets) and one receipt!
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM pellets WHERE project_id = ?`, 3, dstProj.Project.ID)
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM transfer_import_receipts WHERE project_id = ?`, 1, dstProj.Project.ID)

	// 2. Retry a lost response AFTER destination mutates further (new pellet + closed/purged --map-ref target + project rename!).
	if _, err := dstPellets.CreatePellet(ctx, dstProj, storage.NewPellet{Title: "Post-import pellet"}); err != nil {
		t.Fatal(err)
	}
	if _, err := dstPellets.TransitionPellet(ctx, dstProj, existingTarget.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	if _, err := dstPellets.PurgeClosedPellets(ctx, dstProj.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	replayed, err := applyImportToDB(t, dstDB, "core", snap1, opts, plan1.PlanToken)
	if err != nil {
		t.Fatalf("lost-response replay failed after subsequent mutations: %v", err)
	}
	if !replayed.Replayed || !reflect.DeepEqual(replayed.IDMap, receipts[0].IDMap) {
		t.Fatalf("unexpected lost-response replay: %+v", replayed)
	}

	// 3. Reusing committed token with different options is rejected with import_token_mismatch.
	if _, err := applyImportToDB(t, dstDB, "core", snap1, storage.ImportOptions{KeepUnmapped: true}, plan1.PlanToken); domain.PublicError(err).Code != "import_token_mismatch" {
		t.Fatalf("expected import_token_mismatch for changed options, got %v", err)
	}

	// 4. Altered content under the SAME export UUID is rejected in BOTH preview and apply!
	altered := snap1
	altered.Digest = strings.Repeat("f", 64)
	if _, err := planImportFromDB(t, dstDB, "core", altered, storage.ImportOptions{CopyAgain: true, KeepUnmapped: true}); domain.PublicError(err).Code != "import_uuid_digest_mismatch" {
		t.Fatalf("expected import_uuid_digest_mismatch in preview, got %v", err)
	}
	if _, err := applyImportToDB(t, dstDB, "core", altered, opts, plan1.PlanToken); domain.PublicError(err).Code != "import_uuid_digest_mismatch" {
		t.Fatalf("expected import_uuid_digest_mismatch in apply, got %v", err)
	}

	// 5. Repeat import without --copy-again is blocked in preview and rejected in apply!
	repeatBlocked, err := planImportFromDB(t, dstDB, "core", snap1, storage.ImportOptions{
		RenameGroups: []storage.ImportGroupRule{{Source: "shared", Target: "shared-v2"}},
		KeepUnmapped: true,
	})
	if err != nil {
		t.Fatalf("repeat blocked preview: %v", err)
	}
	if repeatBlocked.Applicable || repeatBlocked.PlanToken != "" || len(repeatBlocked.Conflicts) == 0 || repeatBlocked.Conflicts[0].Kind != "already_imported" {
		t.Fatalf("expected already_imported conflict without --copy-again, got %+v", repeatBlocked)
	}
	if _, err := applyImportToDB(t, dstDB, "core", snap1, storage.ImportOptions{
		RenameGroups: []storage.ImportGroupRule{{Source: "shared", Target: "shared-v2"}},
		KeepUnmapped: true,
	}, "imp_nonexistent_token"); domain.PublicError(err).Code != "import_already_applied" {
		t.Fatalf("expected import_already_applied without --copy-again, got %v", err)
	}

	// 6. Intentional repeat copy WITH --copy-again commits a fresh copy and records receipt #2!
	copyAgainOpts := storage.ImportOptions{
		CopyAgain:    true,
		RenameGroups: []storage.ImportGroupRule{{Source: "shared", Target: "shared-copy"}},
		KeepUnmapped: true,
	}
	copyAgainPlan, err := planImportFromDB(t, dstDB, "core", snap1, copyAgainOpts)
	if err != nil || !copyAgainPlan.Applicable || copyAgainPlan.PlanToken == "" || copyAgainPlan.PlanToken == plan1.PlanToken {
		t.Fatalf("copy-again plan: %+v err=%v", copyAgainPlan, err)
	}
	copyAgainReceipt, err := applyImportToDB(t, dstDB, "core", snap1, copyAgainOpts, copyAgainPlan.PlanToken)
	if err != nil || copyAgainReceipt.Replayed {
		t.Fatalf("copy-again apply: %+v %v", copyAgainReceipt, err)
	}
	if copyAgainReceipt.IDMap[0].DestinationID != "core-5" || copyAgainReceipt.IDMap[1].DestinationID != "core-6" {
		t.Fatalf("unexpected copy-again IDMap: %+v", copyAgainReceipt.IDMap)
	}
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM transfer_import_receipts WHERE project_id = ?`, 2, dstProj.Project.ID)

	// 7. The SAME transfer file can seed a SECOND project ("beta") in the same DB without --copy-again!
	betaOpts := storage.ImportOptions{KeepUnmapped: true}
	betaPlan, err := planImportFromDB(t, dstDB, "beta", snap1, betaOpts)
	if err != nil || !betaPlan.Applicable {
		t.Fatalf("beta plan: %+v %v", betaPlan, err)
	}
	if _, err := applyImportToDB(t, dstDB, "beta", snap1, betaOpts, betaPlan.PlanToken); err != nil {
		t.Fatalf("beta apply: %v", err)
	}
	assertQueryIntWithArgs(t, dstPellets.db, `SELECT COUNT(*) FROM pellets WHERE project_id = ?`, 2, dstProj2.Project.ID)

	// 8. Race two DIFFERENT exports against the same project ("beta"): one commits, the other rejects with stale_import_plan!
	snap3 := exportProjectToFile(t, srcDB, "api", storage.ExportSelection{All: true}, filepath.Join(dir, "exp3.sqlite"))
	optsA := storage.ImportOptions{RenameGroups: []storage.ImportGroupRule{{Source: "shared", Target: "shared-a"}}, KeepUnmapped: true}
	optsB := storage.ImportOptions{RenameGroups: []storage.ImportGroupRule{{Source: "shared", Target: "shared-b"}}, KeepUnmapped: true}
	planA, err := planImportFromDB(t, dstDB, "beta", snapOther, optsA)
	if err != nil || !planA.Applicable {
		t.Fatalf("planA: %+v %v", planA, err)
	}
	planB, err := planImportFromDB(t, dstDB, "beta", snap3, optsB)
	if err != nil || !planB.Applicable {
		t.Fatalf("planB: %+v %v", planB, err)
	}

	raceGate := make(chan struct{})
	var errA, errB error
	var raceWG sync.WaitGroup
	raceWG.Add(2)
	go func() {
		defer raceWG.Done()
		<-raceGate
		_, errA = applyImportToDB(t, dstDB, "beta", snapOther, optsA, planA.PlanToken)
	}()
	go func() {
		defer raceWG.Done()
		<-raceGate
		_, errB = applyImportToDB(t, dstDB, "beta", snap3, optsB, planB.PlanToken)
	}()
	close(raceGate)
	raceWG.Wait()

	winners := 0
	stales := 0
	for _, err := range []error{errA, errB} {
		if err == nil {
			winners++
		} else if domain.PublicError(err).Code == "stale_import_plan" {
			stales++
		} else {
			t.Fatalf("unexpected concurrent different-export error: %v", err)
		}
	}
	if winners != 1 || stales != 1 {
		t.Fatalf("expected 1 winner and 1 stale_import_plan, got winners=%d stales=%d (errA=%v, errB=%v)", winners, stales, errA, errB)
	}
	assertDBIntegrityAndFTS(t, dstDB)
}

func TestApplyImportEmptyExportRepeatedCopyAgainProducesDistinctTokens(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "src.db")
	dstDB := filepath.Join(dir, "dst.db")

	registerTestProject(t, srcDB, "empty")
	registerTestProject(t, dstDB, "dst")
	snap := exportProjectToFile(t, srcDB, "empty", storage.ExportSelection{All: true}, filepath.Join(dir, "empty.sqlite"))

	p1, err := planImportFromDB(t, dstDB, "dst", snap, storage.ImportOptions{})
	if err != nil || !p1.Applicable {
		t.Fatalf("p1: %+v %v", p1, err)
	}
	if _, err := applyImportToDB(t, dstDB, "dst", snap, storage.ImportOptions{}, p1.PlanToken); err != nil {
		t.Fatalf("apply 1: %v", err)
	}

	p2, err := planImportFromDB(t, dstDB, "dst", snap, storage.ImportOptions{CopyAgain: true})
	if err != nil || !p2.Applicable || p2.PlanToken == p1.PlanToken {
		t.Fatalf("p2: %+v %v", p2, err)
	}
	if _, err := applyImportToDB(t, dstDB, "dst", snap, storage.ImportOptions{CopyAgain: true}, p2.PlanToken); err != nil {
		t.Fatalf("apply 2: %v", err)
	}

	p3, err := planImportFromDB(t, dstDB, "dst", snap, storage.ImportOptions{CopyAgain: true})
	if err != nil || !p3.Applicable || p3.PlanToken == p2.PlanToken || p3.PlanToken == p1.PlanToken {
		t.Fatalf("expected distinct token on 2nd --copy-again of empty transfer: p1=%s p2=%s p3=%+v err=%v", p1.PlanToken, p2.PlanToken, p3, err)
	}
	r3, err := applyImportToDB(t, dstDB, "dst", snap, storage.ImportOptions{CopyAgain: true}, p3.PlanToken)
	if err != nil || r3.Replayed {
		t.Fatalf("apply 3: %+v %v", r3, err)
	}
}
