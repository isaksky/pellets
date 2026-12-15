package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func strPtr(s string) *string { return &s }
func int64Ptr(v int64) *int64 { return &v }

func TestTransferExportWholeProjectAndRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, pellets, groups := groupFixture(t)

	// Rename main project so it has a redirect alias ("oldcode" -> canonical).
	projDB, err := OpenProjectDatabase(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { projDB.Close() })
	oldCode := f.main.Project.Code
	renamed, err := projDB.RenameProject(ctx, storage.ProjectRenameRequest{
		ProjectID: f.main.Project.ID,
		NewCode:   "api",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.main.Project = renamed.Project

	// Create groups: one populated with context, one empty with context, one empty without context.
	parserGroup, err := groups.CreateGroupWithContext(ctx, f.main.Project, "parser", "# Parser\nSee "+oldCode+"-999 and api-2.\n")
	if err != nil {
		t.Fatal(err)
	}
	_, err = groups.CreateGroupWithContext(ctx, f.main.Project, "empty-notes", "Empty group instructions")
	if err != nil {
		t.Fatal(err)
	}
	_, err = groups.CreateGroup(ctx, f.main.Project, "empty-plain")
	if err != nil {
		t.Fatal(err)
	}

	// Create pellets covering every status, preferences, external ID, review checkpoint,
	// purged target, purged highest number, and removed review checkpoint.
	p1, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:           "First task",
		Description:     "Done work",
		Group:           strPtr(parserGroup.Name),
		ExternalID:      strPtr("EXT-1"),
		Model:           strPtr("gpt-5"),
		ReasoningEffort: strPtr("high"),
	})
	if err != nil {
		t.Fatal(err)
	}
	p2, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:       "Second task",
		Description: "Mentions " + oldCode + "-1 and api-404.",
		Group:       strPtr(parserGroup.Name),
	})
	if err != nil {
		t.Fatal(err)
	}
	p3, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:       "Active before in-progress",
		Description: "Higher priority open task",
	})
	if err != nil {
		t.Fatal(err)
	}
	p4, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:  "Deferred task",
		Status: domain.PelletMaybeLater,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Create review checkpoint targeting p1 and p2.
	cp, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:         "Review parser",
		Description:   "Check " + oldCode + "-2",
		Kind:          domain.PelletReviewCheckpoint,
		ReviewTargets: []domain.PelletReference{p1.Reference, p2.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Create a second review checkpoint and mark it removed (web defer with removal row).
	removedCP, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:         "Removed review",
		Kind:          domain.PelletReviewCheckpoint,
		ReviewTargets: []domain.PelletReference{p2.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Create a highest-numbered pellet, close and purge it (and close+purge p1) so
	// next_pellet_number stays higher than max surviving number and cp has a purged target!
	pHighest, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Will be purged highest"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []domain.PelletReference{p1.Reference, pHighest.Reference} {
		if _, err := pellets.TransitionPellet(ctx, f.main, ref, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pellets.PurgeClosedPellets(ctx, f.main.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}

	// Edit p2 after checkpoint snapshot so live vs snapshot title differ.
	if _, err := pellets.UpdatePellet(ctx, f.main, p2.Reference, storage.PelletChanges{Title: strPtr("Second task edited")}); err != nil {
		t.Fatal(err)
	}
	// Move p3 before p2 and start p2 (so open p3 has lower priority than in_progress p2).
	if _, err := pellets.MovePellet(ctx, f.main, p3.Reference, storage.PelletPlacement{Target: p2.Reference, Before: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := pellets.TransitionPellet(ctx, f.main, p2.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletStart}); err != nil {
		t.Fatal(err)
	}
	// Mark removedCP as removed via checkpoint management (status=maybe_later + removal row).
	webWriter, err := OpenWebWriter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { webWriter.Close() })
	removedCurrent, err := pellets.ReadPellet(ctx, f.main, removedCP.Reference)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := webWriter.RemoveWebCheckpoint(ctx, f.main.Project, removedCP.Reference, storage.PelletVersion(removedCurrent)); err != nil {
		t.Fatal(err)
	}
	// Also create and close one surviving closed pellet to verify completed_at preservation.
	pClosed, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Closed survivor"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pellets.TransitionPellet(ctx, f.main, pClosed.Reference, storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}

	exporter, err := OpenTransferExporter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exporter.Close() })

	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: oldCode}, storage.ExportSelection{All: true})
	if err != nil {
		t.Fatalf("PlanExport(--all): %v", err)
	}
	if plan.Snapshot.Manifest.SourceCode != "api" {
		t.Fatalf("source_code = %q, want api", plan.Snapshot.Manifest.SourceCode)
	}
	if plan.Snapshot.Manifest.SelectionMode != storage.TransferSelectionAll {
		t.Fatalf("selection_mode = %q", plan.Snapshot.Manifest.SelectionMode)
	}
	wantNext := pClosed.Reference.Number + 1
	if plan.Snapshot.Manifest.NextPelletNumber == nil || *plan.Snapshot.Manifest.NextPelletNumber != wantNext {
		t.Fatalf("next_pellet_number = %v, want %d", plan.Snapshot.Manifest.NextPelletNumber, wantNext)
	}
	if !reflect.DeepEqual(plan.Snapshot.Aliases, []string{oldCode}) {
		t.Fatalf("aliases = %v, want [%s]", plan.Snapshot.Aliases, oldCode)
	}
	if len(plan.Snapshot.Groups) != 3 {
		t.Fatalf("groups = %+v, want 3 including empty groups", plan.Snapshot.Groups)
	}
	if len(plan.OmittedTargets) != 0 {
		t.Fatalf("omitted targets = %+v", plan.OmittedTargets)
	}
	if plan.MissingTargetCount != 1 {
		t.Fatalf("missing_target_count = %d, want 1", plan.MissingTargetCount)
	}
	// Verify unresolved mentions include api-1 (purged), api-404, api-999, but NOT api-2 (included).
	gotUnresolved := make([]string, len(plan.UnresolvedMentions))
	for i, m := range plan.UnresolvedMentions {
		gotUnresolved[i] = m.Reference
	}
	if !reflect.DeepEqual(gotUnresolved, []string{"api-1", "api-404", "api-999"}) {
		t.Fatalf("unresolved_mentions = %v, want [api-1 api-404 api-999]", gotUnresolved)
	}

	destPath := filepath.Join(t.TempDir(), "whole.sqlite")
	manifest, err := WriteTransferFile(ctx, destPath, plan.Snapshot)
	if err != nil {
		t.Fatalf("WriteTransferFile: %v", err)
	}
	if manifest.ExportUUID == "" {
		t.Fatal("expected generated export_uuid")
	}

	// Verify no companion files exist.
	for _, companion := range transferCompanionPaths(destPath) {
		if _, err := os.Stat(companion); !os.IsNotExist(err) {
			t.Fatalf("unexpected companion file %s: %v", companion, err)
		}
	}

	// Read back through the untrusted read-only validator and verify exact round-trip.
	loaded, err := ReadTransferFile(ctx, destPath)
	if err != nil {
		t.Fatalf("ReadTransferFile: %v", err)
	}
	if len(loaded.Digest) != 64 {
		t.Fatalf("digest = %q, want 64-char sha256 hex", loaded.Digest)
	}
	if loaded.Manifest.ExportUUID != manifest.ExportUUID || loaded.Manifest.SourceCode != "api" {
		t.Fatalf("loaded manifest = %+v", loaded.Manifest)
	}
	if !reflect.DeepEqual(loaded.Aliases, plan.Snapshot.Aliases) ||
		!reflect.DeepEqual(loaded.Groups, plan.Snapshot.Groups) ||
		!reflect.DeepEqual(loaded.Targets, plan.Snapshot.Targets) {
		t.Fatalf("loaded transfer mismatch:\ngot  %+v\nwant %+v", loaded, plan.Snapshot)
	}

	// Verify active_rank order: p3 (open, moved before p2) must come before p2 (in_progress).
	byNum := make(map[int64]storage.TransferPellet, len(loaded.Pellets))
	for _, p := range loaded.Pellets {
		byNum[p.SourceNumber] = p
	}
	if byNum[p3.Reference.Number].ActiveRank == nil || byNum[p2.Reference.Number].ActiveRank == nil {
		t.Fatalf("missing active ranks: p3=%+v p2=%+v", byNum[p3.Reference.Number], byNum[p2.Reference.Number])
	}
	if *byNum[p3.Reference.Number].ActiveRank >= *byNum[p2.Reference.Number].ActiveRank {
		t.Fatalf("active rank order wrong: p3=%d p2=%d", *byNum[p3.Reference.Number].ActiveRank, *byNum[p2.Reference.Number].ActiveRank)
	}
	if byNum[p2.Reference.Number].Status != domain.PelletInProgress {
		t.Fatalf("p2 status = %q, want in_progress", byNum[p2.Reference.Number].Status)
	}
	if !byNum[removedCP.Reference.Number].ReviewRemoved || byNum[removedCP.Reference.Number].Status != domain.PelletMaybeLater {
		t.Fatalf("removed checkpoint = %+v", byNum[removedCP.Reference.Number])
	}
	if byNum[p4.Reference.Number].ActiveRank != nil || byNum[pClosed.Reference.Number].CompletedAt == nil {
		t.Fatalf("inactive pellets = p4:%+v pClosed:%+v", byNum[p4.Reference.Number], byNum[pClosed.Reference.Number])
	}
	// Verify snapshot title on target differs from edited live pellet title.
	var foundP1Target, foundP2Target bool
	for _, tgt := range loaded.Targets {
		if tgt.CheckpointNumber == cp.Reference.Number && tgt.TargetNumber == p1.Reference.Number {
			foundP1Target = true
			if !tgt.TargetMissing || tgt.Title != "First task" {
				t.Fatalf("purged target = %+v", tgt)
			}
		}
		if tgt.CheckpointNumber == cp.Reference.Number && tgt.TargetNumber == p2.Reference.Number {
			foundP2Target = true
			if tgt.TargetMissing || tgt.Title != "Second task" {
				t.Fatalf("surviving target snapshot = %+v", tgt)
			}
		}
	}
	if !foundP1Target || !foundP2Target {
		t.Fatalf("expected both targets for checkpoint %d: %+v", cp.Reference.Number, loaded.Targets)
	}
}

func TestTransferOverlappingSelectionsMissingTargetsAndPrivateContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, pellets, groups := groupFixture(t)

	projDB, err := OpenProjectDatabase(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { projDB.Close() })
	oldCode := f.main.Project.Code
	renamed, err := projDB.RenameProject(ctx, storage.ProjectRenameRequest{ProjectID: f.main.Project.ID, NewCode: "api"})
	if err != nil {
		t.Fatal(err)
	}
	f.main.Project = renamed.Project

	if _, err := groups.CreateGroupWithContext(ctx, f.main.Project, "parser", "Parser context"); err != nil {
		t.Fatal(err)
	}
	if _, err := groups.CreateGroupWithContext(ctx, f.main.Project, "secret", "TOP SECRET GROUP INSTRUCTIONS"); err != nil {
		t.Fatal(err)
	}
	if _, err := groups.CreateGroupWithContext(ctx, f.main.Project, "target-grp", "Target private instructions"); err != nil {
		t.Fatal(err)
	}

	pParser1, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Parser 1", Group: strPtr("parser")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Parser 2", Group: strPtr("parser")}); err != nil {
		t.Fatal(err)
	}
	pSecretSelected, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Secret selected", Group: strPtr("secret")})
	if err != nil {
		t.Fatal(err)
	}
	pSecretSibling, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Secret sibling NOT selected", Group: strPtr("secret")})
	if err != nil {
		t.Fatal(err)
	}
	pTarget, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Target pellet", Group: strPtr("target-grp")})
	if err != nil {
		t.Fatal(err)
	}
	pTargetSibling, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Target sibling NOT selected", Group: strPtr("target-grp")})
	if err != nil {
		t.Fatal(err)
	}
	cp, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{
		Title:         "Checkpoint",
		Kind:          domain.PelletReviewCheckpoint,
		ReviewTargets: []domain.PelletReference{pParser1.Reference, pTarget.Reference},
	})
	if err != nil {
		t.Fatal(err)
	}

	exporter, err := OpenTransferExporter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exporter.Close() })

	// 1. Overlapping selectors: --group parser twice + --pellet parser member (via alias!) + --pellet secret member.
	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: "api"}, storage.ExportSelection{
		Groups: []string{"parser", "parser"},
		Pellets: []domain.PelletReference{
			{ProjectCode: oldCode, Number: pParser1.Reference.Number},
			pParser1.Reference,
			pSecretSelected.Reference,
		},
	})
	if err != nil {
		t.Fatalf("overlapping plan: %v", err)
	}
	if plan.Snapshot.Manifest.SelectionMode != storage.TransferSelectionPartial || plan.Snapshot.Manifest.NextPelletNumber != nil {
		t.Fatalf("partial manifest = %+v", plan.Snapshot.Manifest)
	}
	// Must have exactly 3 pellets: pParser1, pParser2, pSecretSelected (NO pSecretSibling, NO cp!).
	if len(plan.Snapshot.Pellets) != 3 {
		t.Fatalf("pellets = %+v, want 3", plan.Snapshot.Pellets)
	}
	for _, p := range plan.Snapshot.Pellets {
		if p.SourceNumber == pSecretSibling.Reference.Number || p.SourceNumber == cp.Reference.Number {
			t.Fatalf("unexpected unselected pellet %d included", p.SourceNumber)
		}
	}
	// Must carry full secret group context and flag private context warning!
	if len(plan.Snapshot.Groups) != 2 {
		t.Fatalf("groups = %+v, want parser and secret", plan.Snapshot.Groups)
	}
	foundImplicitSecret := false
	for _, pc := range plan.PrivateContext {
		if pc.Group == "secret" && pc.Implicit && pc.ContextBytes == len("TOP SECRET GROUP INSTRUCTIONS") &&
			reflect.DeepEqual(pc.CarriedBy, []string{pSecretSelected.Reference.String()}) {
			foundImplicitSecret = true
		}
	}
	if !foundImplicitSecret {
		t.Fatalf("expected implicit private context for secret group, got %+v", plan.PrivateContext)
	}
	if len(plan.Warnings) == 0 || !strings.Contains(plan.Warnings[0], "secret") {
		t.Fatalf("expected private context warning, got %v", plan.Warnings)
	}

	// 2. Selecting checkpoint without target reports omitted target.
	omittedPlan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: "api"}, storage.ExportSelection{
		Groups:  []string{"parser"},
		Pellets: []domain.PelletReference{cp.Reference},
	})
	if err != nil {
		t.Fatalf("omitted target plan: %v", err)
	}
	wantOmitted := []storage.ExportOmittedTarget{{
		Target:      pTarget.Reference.String(),
		Checkpoints: []string{cp.Reference.String()},
	}}
	if !reflect.DeepEqual(omittedPlan.OmittedTargets, wantOmitted) {
		t.Fatalf("omitted targets = %+v, want %+v", omittedPlan.OmittedTargets, wantOmitted)
	}

	// 3. Re-running with --include-targets pulls in pTarget and target-grp context, NOT pTargetSibling.
	includedPlan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: "api"}, storage.ExportSelection{
		Groups:         []string{"parser"},
		Pellets:        []domain.PelletReference{cp.Reference},
		IncludeTargets: true,
	})
	if err != nil {
		t.Fatalf("include-targets plan: %v", err)
	}
	if len(includedPlan.OmittedTargets) != 0 {
		t.Fatalf("omitted targets = %+v, want empty", includedPlan.OmittedTargets)
	}
	if !reflect.DeepEqual(includedPlan.AddedTargets, []string{pTarget.Reference.String()}) {
		t.Fatalf("added targets = %v, want [%s]", includedPlan.AddedTargets, pTarget.Reference.String())
	}
	for _, p := range includedPlan.Snapshot.Pellets {
		if p.SourceNumber == pTargetSibling.Reference.Number {
			t.Fatalf("target sibling %d must not be included", p.SourceNumber)
		}
	}
	foundTargetGroup := false
	for _, g := range includedPlan.Snapshot.Groups {
		if g.Name == "target-grp" && g.Context == "Target private instructions" {
			foundTargetGroup = true
		}
	}
	if !foundTargetGroup {
		t.Fatalf("expected target-grp context, got %+v", includedPlan.Snapshot.Groups)
	}

	// 4. Case-sensitive unknown group and foreign pellet are rejected.
	_, err = exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: "api"}, storage.ExportSelection{
		Groups: []string{"Parser"},
	})
	assertDomainErrorCode(t, err, "group_not_found")

	_, err = exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: "api"}, storage.ExportSelection{
		Pellets: []domain.PelletReference{{ProjectCode: f.other.Project.Code, Number: 1}},
	})
	assertDomainErrorCode(t, err, "reference_project_mismatch")
}

func TestTransferIsolationExcludesUnrelatedProjectMemoriesAndMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, pellets, groups := groupFixture(t)

	// Populate main project with a pellet and a memory.
	if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Main task"}); err != nil {
		t.Fatal(err)
	}
	memRepo, err := OpenMemoryRepository(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memRepo.Close() })
	if _, err := memRepo.CreateMemory(ctx, f.main.Project, storage.NewMemory{
		Text:      "SENTINEL_MAIN_MEMORY_SECRET",
		CreatedBy: domain.MemoryCreatedByHuman,
	}); err != nil {
		t.Fatal(err)
	}

	// Populate unrelated project with groups, pellets, redirect, and memory.
	if _, err := groups.CreateGroupWithContext(ctx, f.other.Project, "SENTINEL_OTHER_GROUP", "SENTINEL_OTHER_CONTEXT"); err != nil {
		t.Fatal(err)
	}
	if _, err := pellets.CreatePellet(ctx, f.other, storage.NewPellet{
		Title:       "SENTINEL_OTHER_TITLE",
		Description: "SENTINEL_OTHER_DESC",
		Group:       strPtr("SENTINEL_OTHER_GROUP"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := memRepo.CreateMemory(ctx, f.other.Project, storage.NewMemory{
		Text:      "SENTINEL_OTHER_MEMORY",
		CreatedBy: domain.MemoryCreatedByHuman,
	}); err != nil {
		t.Fatal(err)
	}

	exporter, err := OpenTransferExporter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exporter.Close() })

	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: f.main.Project.Code}, storage.ExportSelection{All: true})
	if err != nil {
		t.Fatal(err)
	}
	destPath := filepath.Join(t.TempDir(), "isolated.sqlite")
	if _, err := WriteTransferFile(ctx, destPath, plan.Snapshot); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(destPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, sentinel := range []string{
		"SENTINEL_MAIN_MEMORY_SECRET",
		"SENTINEL_OTHER_GROUP",
		"SENTINEL_OTHER_CONTEXT",
		"SENTINEL_OTHER_TITLE",
		"SENTINEL_OTHER_DESC",
		"SENTINEL_OTHER_MEMORY",
		f.main.Workspace.RootPath.Value,
		f.main.Project.GitCommonDir.Value,
	} {
		if sentinel != "" && bytes.Contains(raw, []byte(sentinel)) {
			t.Fatalf("exported SQLite bytes leaked unrelated data %q", sentinel)
		}
	}
}

func TestTransferAtomicPublicationNoOverwriteAndConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, pellets, _ := groupFixture(t)
	if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Atomic task"}); err != nil {
		t.Fatal(err)
	}

	exporter, err := OpenTransferExporter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exporter.Close() })

	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: f.main.Project.Code}, storage.ExportSelection{All: true})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Existing file must never be overwritten.
	dir := t.TempDir()
	existing := filepath.Join(dir, "existing.sqlite")
	if err := os.WriteFile(existing, []byte("keep-me-intact"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = WriteTransferFile(ctx, existing, plan.Snapshot)
	assertDomainErrorCode(t, err, "export_path_exists")
	got, err := os.ReadFile(existing)
	if err != nil || string(got) != "keep-me-intact" {
		t.Fatalf("existing file was modified: %q %v", got, err)
	}

	// 2. Concurrent publication race to the exact same path: exactly 1 succeeds,
	//    rest fail with export_path_exists, zero leftover temp or companion files.
	raceDir := t.TempDir()
	raceDest := filepath.Join(raceDir, "race.sqlite")
	const workers = 8
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, writeErr := WriteTransferFile(ctx, raceDest, plan.Snapshot)
			errs <- writeErr
		}()
	}
	wg.Wait()
	close(errs)

	successes := 0
	for writeErr := range errs {
		if writeErr == nil {
			successes++
		} else {
			assertDomainErrorCode(t, writeErr, "export_path_exists")
		}
	}
	if successes != 1 {
		t.Fatalf("concurrent publish successes = %d, want 1", successes)
	}
	if _, err := ReadTransferFile(ctx, raceDest); err != nil {
		t.Fatalf("published race file invalid: %v", err)
	}
	entries, err := os.ReadDir(raceDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "race.sqlite" {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("leftover files after concurrent publish: %v", names)
	}
}

func TestReadTransferFileRejectsUntrustedAndMalformedDatabases(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, pellets, _ := groupFixture(t)
	if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Valid task"}); err != nil {
		t.Fatal(err)
	}
	exporter, err := OpenTransferExporter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exporter.Close() })
	plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: f.main.Project.Code}, storage.ExportSelection{All: true})
	if err != nil {
		t.Fatal(err)
	}

	makeValid := func(t *testing.T) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "snap.sqlite")
		if _, err := WriteTransferFile(ctx, p, plan.Snapshot); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := ReadTransferFile(ctx, filepath.Join(t.TempDir(), "missing.sqlite"))
		assertDomainErrorCode(t, err, "transfer_file_not_found")
	})

	t.Run("non-sqlite file", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "text.sqlite")
		if err := os.WriteFile(p, []byte(strings.Repeat("not a sqlite database!", 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("live pellets database rejected", func(t *testing.T) {
		_, err := ReadTransferFile(ctx, f.path)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("unsupported format version rejected", func(t *testing.T) {
		p := makeValid(t)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint32(raw[60:64], 99)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "unsupported_transfer_format_version")
	})

	t.Run("wrong application_id rejected", func(t *testing.T) {
		p := makeValid(t)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		binary.BigEndian.PutUint32(raw[68:72], 0x12345678)
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("WAL mode file rejected", func(t *testing.T) {
		p := makeValid(t)
		db, err := sql.Open(driverName, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("PRAGMA journal_mode = WAL"); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		_ = os.Remove(p + "-wal")
		_ = os.Remove(p + "-shm")
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("stray companion file rejected", func(t *testing.T) {
		p := makeValid(t)
		if err := os.WriteFile(p+"-wal", []byte("junk"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("unexpected trigger rejected", func(t *testing.T) {
		p := makeValid(t)
		db, err := sql.Open(driverName, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TRIGGER evil AFTER INSERT ON aliases BEGIN SELECT 1; END`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("unexpected view rejected", func(t *testing.T) {
		p := makeValid(t)
		db, err := sql.Open(driverName, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE VIEW evil_view AS SELECT 1`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("unexpected extra table rejected", func(t *testing.T) {
		p := makeValid(t)
		db, err := sql.Open(driverName, p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE extra (id INTEGER PRIMARY KEY)`); err != nil {
			db.Close()
			t.Fatal(err)
		}
		db.Close()
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("corrupt sqlite payload rejected", func(t *testing.T) {
		p := makeValid(t)
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for i := len(raw) - 512; i < len(raw); i++ {
			raw[i] ^= 0xFF
		}
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = ReadTransferFile(ctx, p)
		assertDomainErrorCode(t, err, "invalid_transfer_file")
	})

	t.Run("domain invariants rejected", func(t *testing.T) {
		now := time.Now().UTC().Truncate(time.Millisecond)
		base := storage.TransferSnapshot{
			Manifest: storage.TransferManifest{
				ExportUUID:       "11111111-1111-4111-8111-111111111111",
				FormatVersion:    1,
				ExportedAt:       now,
				SourceCode:       "api",
				SelectionMode:    storage.TransferSelectionAll,
				NextPelletNumber: int64Ptr(3),
			},
			Aliases: []string{"svc"},
			Groups:  []storage.TransferGroup{{GroupKey: 1, Name: "g1", Context: "ctx"}},
			Pellets: []storage.TransferPellet{
				{
					SourceNumber: 1, GroupKey: int64Ptr(1), Kind: domain.PelletOrdinary,
					Title: "One", Status: domain.PelletOpen, ActiveRank: int64Ptr(1),
					CreatedAt: now, UpdatedAt: now,
				},
				{
					SourceNumber: 2, Kind: domain.PelletReviewCheckpoint,
					Title: "Rev", Status: domain.PelletOpen, ActiveRank: int64Ptr(2),
					CreatedAt: now, UpdatedAt: now,
				},
			},
			Targets: []storage.TransferTarget{
				{
					CheckpointNumber: 2, Ordinal: 0, TargetNumber: 1, TargetMissing: false,
					SelectedReference: "api-1", Title: "One",
				},
			},
		}
		if err := ValidateTransferSnapshot(base); err != nil {
			t.Fatalf("base snapshot should be valid: %v", err)
		}

		cases := []struct {
			name   string
			mutate func(*storage.TransferSnapshot)
		}{
			{"alias equals source_code", func(s *storage.TransferSnapshot) { s.Aliases = []string{"api"} }},
			{"next_pellet_number not greater than source_number", func(s *storage.TransferSnapshot) { s.Manifest.NextPelletNumber = int64Ptr(2) }},
			{"partial with next_pellet_number", func(s *storage.TransferSnapshot) { s.Manifest.SelectionMode = storage.TransferSelectionPartial }},
			{"non-contiguous active_rank", func(s *storage.TransferSnapshot) { s.Pellets[1].ActiveRank = int64Ptr(3) }},
			{"review_removed on open checkpoint", func(s *storage.TransferSnapshot) { s.Pellets[1].ReviewRemoved = true }},
			{"updated_at before created_at", func(s *storage.TransferSnapshot) { s.Pellets[0].UpdatedAt = now.Add(-time.Second) }},
			{"closed without completed_at", func(s *storage.TransferSnapshot) {
				s.Pellets[0].Status = domain.PelletClosed
				s.Pellets[0].ActiveRank = nil
			}},
			{"checkpoint with zero targets", func(s *storage.TransferSnapshot) { s.Targets = nil }},
			{"missing target exists in pellets", func(s *storage.TransferSnapshot) { s.Targets[0].TargetMissing = true }},
			{"surviving target absent from pellets", func(s *storage.TransferSnapshot) {
				s.Targets[0].TargetNumber = 99
				s.Targets[0].SelectedReference = "api-99"
			}},
			{"non-contiguous target ordinal", func(s *storage.TransferSnapshot) { s.Targets[0].Ordinal = 1 }},
			{"selected_reference number mismatch", func(s *storage.TransferSnapshot) { s.Targets[0].SelectedReference = "api-99" }},
		}
		for _, tc := range cases {
			snap := base
			snap.Aliases = append([]string(nil), base.Aliases...)
			snap.Groups = append([]storage.TransferGroup(nil), base.Groups...)
			snap.Pellets = append([]storage.TransferPellet(nil), base.Pellets...)
			snap.Targets = append([]storage.TransferTarget(nil), base.Targets...)
			tc.mutate(&snap)
			if err := ValidateTransferSnapshot(snap); err == nil {
				t.Fatalf("%s: expected validation error, got nil", tc.name)
			}
		}
	})
}

func TestOpenTransferExporterIsReadOnlyAndRejectsUnsupportedSchemas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	assertDatabaseUnchanged := func(t *testing.T, path string, wantBytes []byte, wantVersion int) {
		t.Helper()
		gotBytes, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read database %q after export attempt: %v", path, err)
		}
		if !bytes.Equal(gotBytes, wantBytes) {
			t.Fatalf("export mutated source database %q", path)
		}
		if _, err := os.Lstat(path + "-journal"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("export left unexpected journal %q: %v", path+"-journal", err)
		}
		isWAL := len(wantBytes) >= 20 && wantBytes[18] == 2 && wantBytes[19] == 2
		if isWAL {
			// Opening a WAL-mode database with mode=ro in a writable directory
			// may create a 0-byte -wal and -shm index for WAL visibility, but
			// must never write WAL frames.
			if info, err := os.Lstat(path + "-wal"); err == nil && info.Size() != 0 {
				t.Fatalf("export wrote %d bytes to WAL sidecar %q", info.Size(), path+"-wal")
			} else if err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stat WAL sidecar %q: %v", path+"-wal", err)
			}
		} else {
			for _, suffix := range []string{"-wal", "-shm"} {
				if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("export left unexpected sidecar %q: %v", path+suffix, err)
				}
			}
		}
		raw := openRawDatabase(t, path)
		defer raw.Close()
		assertPragmaInt(t, raw, "user_version", wantVersion)
	}

	t.Run("rejects released older fixture without migrating", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "released-v26.db")
		copyDatabaseFixture(t, path, "testdata/released-v26.db")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on schema v26")
		}
		assertDomainErrorCode(t, err, "schema_version_unsupported")
		assertDatabaseUnchanged(t, path, before, 26)
	})

	t.Run("rejects previous WAL schema version without migrating", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "v27.db")
		olderDB, err := openWithMigrations(ctx, path, migrations[:LatestSchemaVersion-1])
		if err != nil {
			t.Fatal(err)
		}
		if err := olderDB.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on v27")
		}
		assertDomainErrorCode(t, err, "schema_version_unsupported")
		assertDatabaseUnchanged(t, path, before, LatestSchemaVersion-1)
	})

	t.Run("rejects uninitialized version 0 database without migrating", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "empty.db")
		raw := openRawDatabase(t, path)
		if _, err := raw.Exec("CREATE TABLE dummy (id INTEGER PRIMARY KEY); DROP TABLE dummy;"); err != nil {
			raw.Close()
			t.Fatal(err)
		}
		if err := raw.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on version 0")
		}
		assertDomainErrorCode(t, err, "schema_version_unsupported")
		assertDatabaseUnchanged(t, path, before, 0)
	})

	t.Run("rejects newer schema version unchanged", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "newer.db")
		db := openTestDatabase(t, path)
		if _, err := db.Exec("PRAGMA user_version = 999"); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on newer schema")
		}
		assertDomainErrorCode(t, err, "schema_too_new")
		assertDatabaseUnchanged(t, path, before, 999)
	})

	t.Run("rejects tampered schema claiming latest version", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "tampered.db")
		db := openTestDatabase(t, path)
		if _, err := db.Exec("CREATE TABLE rogue (id INTEGER PRIMARY KEY)"); err != nil {
			db.Close()
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on tampered schema")
		}
		assertDomainErrorCode(t, err, "schema_version_unsupported")
		assertDatabaseUnchanged(t, path, before, LatestSchemaVersion)
	})

	t.Run("does not create missing database file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "nonexistent.db")
		exporter, err := OpenTransferExporter(ctx, path)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on missing path")
		}
		assertDomainErrorCode(t, err, "database_open_failed")
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("missing database path was created: %v", statErr)
		}
	})

	t.Run("enforces query_only and sees live WAL commits without writing", func(t *testing.T) {
		f, pellets, _ := groupFixture(t)
		if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Live WAL task"}); err != nil {
			t.Fatal(err)
		}

		observer := f.open(t)
		defer observer.Close()
		beforeDataVersion := queryDataVersion(t, observer.db)

		exporter, err := OpenTransferExporter(ctx, f.path)
		if err != nil {
			t.Fatalf("OpenTransferExporter on live WAL db: %v", err)
		}
		defer exporter.Close()

		assertPragmaInt(t, exporter.db, "query_only", 1)
		if _, err := exporter.db.Exec("UPDATE pellets SET title = 'forbidden'"); err == nil {
			t.Fatal("query-only exporter unexpectedly allowed UPDATE")
		}
		if _, err := exporter.db.Exec("PRAGMA user_version = 1"); err == nil {
			t.Fatal("query-only exporter unexpectedly allowed PRAGMA user_version write")
		}

		// Commit a second pellet into the WAL after opening the exporter to
		// verify normal WAL visibility is preserved.
		if _, err := pellets.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Later WAL commit"}); err != nil {
			t.Fatal(err)
		}
		beforeDataVersion = queryDataVersion(t, observer.db)
		beforeWALInfo, err := os.Stat(f.path + "-wal")
		if err != nil || beforeWALInfo.Size() == 0 {
			t.Fatalf("expected non-empty live WAL before export, stat=(%v, %v)", beforeWALInfo, err)
		}

		plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: f.main.Project.Code}, storage.ExportSelection{All: true})
		if err != nil {
			t.Fatalf("PlanExport on live WAL db: %v", err)
		}
		if len(plan.Snapshot.Pellets) != 2 || plan.Snapshot.Pellets[0].Title != "Live WAL task" || plan.Snapshot.Pellets[1].Title != "Later WAL commit" {
			t.Fatalf("unexpected exported pellets: %+v", plan.Snapshot.Pellets)
		}
		if err := exporter.Close(); err != nil {
			t.Fatalf("close exporter: %v", err)
		}
		if after := queryDataVersion(t, observer.db); after != beforeDataVersion {
			t.Fatalf("read-only export changed source data_version from %d to %d", beforeDataVersion, after)
		}
		afterWALInfo, err := os.Stat(f.path + "-wal")
		if err != nil || afterWALInfo.Size() != beforeWALInfo.Size() {
			t.Fatalf("read-only export altered/checkpointed live WAL: before=%d after=(%v, %v)", beforeWALInfo.Size(), afterWALInfo, err)
		}
	})

	t.Run("reads cleanly closed read-only file", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX file mode test")
		}
		f := newPelletRepositoryFixture(t)
		repo := f.open(t)
		if _, err := repo.CreatePellet(ctx, f.main, storage.NewPellet{Title: "Read-only file task"}); err != nil {
			repo.Close()
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f.path, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(f.path, 0o600) })

		exporter, err := OpenTransferExporter(ctx, f.path)
		if err != nil {
			t.Fatalf("OpenTransferExporter on 0444 db: %v", err)
		}
		defer exporter.Close()
		plan, err := exporter.PlanExport(ctx, storage.ExportProjectSelector{Code: f.main.Project.Code}, storage.ExportSelection{All: true})
		if err != nil {
			t.Fatalf("PlanExport on 0444 db: %v", err)
		}
		if len(plan.Snapshot.Pellets) != 1 || plan.Snapshot.Pellets[0].Title != "Read-only file task" {
			t.Fatalf("unexpected pellets from 0444 db: %+v", plan.Snapshot.Pellets)
		}
	})

	t.Run("does not recover or mutate rollback database with hot journal", func(t *testing.T) {
		dir := t.TempDir()
		livePath := filepath.Join(dir, "live-rollback.db")
		crashedPath := filepath.Join(dir, "crashed-rollback.db")

		raw := openRawDatabase(t, livePath)
		defer raw.Close()
		setupStmts := []string{
			"PRAGMA journal_mode = DELETE",
			"PRAGMA synchronous = OFF",
			"PRAGMA page_size = 4096",
			"PRAGMA user_version = 26",
			"CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)",
		}
		for _, stmt := range setupStmts {
			if _, err := raw.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
		payload := strings.Repeat("a", 3000)
		for i := 1; i <= 5; i++ {
			if _, err := raw.Exec("INSERT INTO notes (id, body) VALUES (?, ?)", i, payload); err != nil {
				t.Fatalf("insert %d: %v", i, err)
			}
		}
		cleanDB, err := os.ReadFile(livePath)
		if err != nil {
			t.Fatal(err)
		}

		tx, err := raw.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		updatedPayload := strings.Repeat("b", 3000)
		for i := 1; i <= 5; i++ {
			if _, err := tx.Exec("UPDATE notes SET body = ? WHERE id = ?", updatedPayload, i); err != nil {
				_ = tx.Rollback()
				t.Fatalf("update %d: %v", i, err)
			}
		}

		// Capture the rollback journal generated by SQLite before commit, then
		// commit so the modified pages are written to the database file. Pairing
		// the modified database with the pre-commit journal reproduces a crash
		// right before SQLite deletes the journal, deterministically independent
		// of process-wide pcache1 pool pressure.
		beforeJournal, err := os.ReadFile(livePath + "-journal")
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("expected active rollback journal while transaction is open: %v", err)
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
		if err := os.WriteFile(crashedPath, beforeDB, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(crashedPath+"-journal", beforeJournal, 0o600); err != nil {
			t.Fatal(err)
		}

		exporter, err := OpenTransferExporter(ctx, crashedPath)
		if exporter != nil {
			exporter.Close()
			t.Fatal("OpenTransferExporter unexpectedly succeeded on hot-journal database")
		}
		assertDomainErrorCode(t, err, "database_open_failed")
		if public := domain.PublicError(err); !strings.Contains(public.Message, "requires recovery") {
			t.Fatalf("hot-journal error message = %q, want recovery guidance", public.Message)
		}
		afterDB, err := os.ReadFile(crashedPath)
		if err != nil {
			t.Fatalf("read crashed database after export attempt: %v", err)
		}
		if !bytes.Equal(afterDB, beforeDB) {
			t.Fatal("export mutated crashed database bytes (hot-journal recovery ran)")
		}
		afterJournal, err := os.ReadFile(crashedPath + "-journal")
		if err != nil {
			t.Fatalf("hot journal missing or unreadable after export attempt: %v", err)
		}
		if !bytes.Equal(afterJournal, beforeJournal) {
			t.Fatal("export mutated hot journal bytes")
		}
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, statErr := os.Lstat(crashedPath + suffix); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("hot-journal open created unexpected sidecar %q: %v", crashedPath+suffix, statErr)
			}
		}

		// Prove the fixture truly contains a live hot journal that a read-write
		// SQLite open would recover and roll back.
		probePath := filepath.Join(dir, "probe-recovery.db")
		if err := os.WriteFile(probePath, beforeDB, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(probePath+"-journal", beforeJournal, 0o600); err != nil {
			t.Fatal(err)
		}
		probeDB := openRawDatabase(t, probePath)
		assertPragmaInt(t, probeDB, "user_version", 26)
		if err := probeDB.Close(); err != nil {
			t.Fatal(err)
		}
		if _, statErr := os.Lstat(probePath + "-journal"); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected read-write probe to consume hot journal, stat err = %v", statErr)
		}
		recoveredDB, err := os.ReadFile(probePath)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(recoveredDB, beforeDB) {
			t.Fatal("fixture hot journal did not actually rewrite pages on read-write recovery")
		}
	})
}

func TestReadTransferFileHashesAndValidatesOneStableSnapshot(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sha256File := func(t *testing.T, path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		return hex.EncodeToString(sum[:])
	}

	writeSnapshotFile := func(t *testing.T, path, exportUUID, title string) string {
		t.Helper()
		now := time.Now().UTC().Truncate(time.Millisecond)
		snap := storage.TransferSnapshot{
			Manifest: storage.TransferManifest{
				ExportUUID:       exportUUID,
				FormatVersion:    storage.TransferFormatVersion,
				ExportedAt:       now,
				SourceCode:       "api",
				SelectionMode:    storage.TransferSelectionAll,
				NextPelletNumber: int64Ptr(2),
			},
			Aliases: []string{},
			Groups:  []storage.TransferGroup{},
			Pellets: []storage.TransferPellet{
				{
					SourceNumber: 1,
					Kind:         domain.PelletOrdinary,
					Title:        title,
					Status:       domain.PelletOpen,
					ActiveRank:   int64Ptr(1),
					CreatedAt:    now,
					UpdatedAt:    now,
				},
			},
			Targets: []storage.TransferTarget{},
		}
		if _, err := WriteTransferFile(ctx, path, snap); err != nil {
			t.Fatal(err)
		}
		return sha256File(t, path)
	}

	const (
		uuidA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		uuidB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	)

	t.Run("replacing path after hashing returns file A contents with file A digest", func(t *testing.T) {
		dir := t.TempDir()
		targetPath := filepath.Join(dir, "transfer.sqlite")
		replacementPath := filepath.Join(dir, "replacement.sqlite")

		digestA := writeSnapshotFile(t, targetPath, uuidA, "Snapshot A")
		digestB := writeSnapshotFile(t, replacementPath, uuidB, "Snapshot B")
		if digestA == digestB {
			t.Fatal("expected distinct digests for snapshot A and snapshot B")
		}

		var observedStagedPath string
		loaded, err := readTransferFile(ctx, targetPath, transferReadHooks{
			afterStage: func(stagedPath string) error {
				observedStagedPath = stagedPath
				if stagedPath == targetPath {
					t.Fatalf("staged snapshot path must be private and distinct from %q", targetPath)
				}
				return os.Rename(replacementPath, targetPath)
			},
		})
		if err != nil {
			t.Fatalf("readTransferFile during replacement race: %v", err)
		}
		if loaded.Digest != digestA {
			t.Fatalf("digest = %q, want file A digest %q", loaded.Digest, digestA)
		}
		if loaded.Manifest.ExportUUID != uuidA {
			t.Fatalf("export_uuid = %q, want file A UUID %q (digest/content mismatch!)", loaded.Manifest.ExportUUID, uuidA)
		}
		if len(loaded.Pellets) != 1 || loaded.Pellets[0].Title != "Snapshot A" {
			t.Fatalf("pellets = %+v, want Snapshot A", loaded.Pellets)
		}
		// Private staged copy must be cleaned up after return.
		if _, statErr := os.Lstat(observedStagedPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("private staged file %q was not cleaned up: %v", observedStagedPath, statErr)
		}
		if _, statErr := os.Lstat(filepath.Dir(observedStagedPath)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("private staged directory %q was not cleaned up: %v", filepath.Dir(observedStagedPath), statErr)
		}

		// Subsequent read now observes file B with file B's digest.
		after, err := ReadTransferFile(ctx, targetPath)
		if err != nil {
			t.Fatalf("ReadTransferFile after replacement: %v", err)
		}
		if after.Digest != digestB || after.Manifest.ExportUUID != uuidB || after.Pellets[0].Title != "Snapshot B" {
			t.Fatalf("subsequent read = (%q, %q, %+v), want file B (%q, %q)", after.Digest, after.Manifest.ExportUUID, after.Pellets, digestB, uuidB)
		}
	})

	t.Run("unlinking path after staging still validates stable snapshot", func(t *testing.T) {
		dir := t.TempDir()
		targetPath := filepath.Join(dir, "vanish.sqlite")
		digestA := writeSnapshotFile(t, targetPath, uuidA, "Snapshot A")

		loaded, err := readTransferFile(ctx, targetPath, transferReadHooks{
			afterStage: func(string) error {
				return os.Remove(targetPath)
			},
		})
		if err != nil {
			t.Fatalf("readTransferFile after unlink: %v", err)
		}
		if loaded.Digest != digestA || loaded.Manifest.ExportUUID != uuidA {
			t.Fatalf("loaded = (%q, %q), want (%q, %q)", loaded.Digest, loaded.Manifest.ExportUUID, digestA, uuidA)
		}
	})

	t.Run("concurrent atomic replacements never mix digest and contents", func(t *testing.T) {
		dir := t.TempDir()
		srcA := filepath.Join(dir, "srcA.sqlite")
		srcB := filepath.Join(dir, "srcB.sqlite")
		targetPath := filepath.Join(dir, "live.sqlite")

		digestA := writeSnapshotFile(t, srcA, uuidA, "Snapshot A")
		digestB := writeSnapshotFile(t, srcB, uuidB, "Snapshot B")
		bytesA, err := os.ReadFile(srcA)
		if err != nil {
			t.Fatal(err)
		}
		bytesB, err := os.ReadFile(srcB)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(targetPath, bytesA, 0o600); err != nil {
			t.Fatal(err)
		}

		var stop atomic.Bool
		var swapWG sync.WaitGroup
		swapWG.Add(1)
		go func() {
			defer swapWG.Done()
			useB := true
			for i := 0; !stop.Load(); i++ {
				payload := bytesA
				if useB {
					payload = bytesB
				}
				useB = !useB
				tmp := filepath.Join(dir, "swap.tmp")
				if err := os.WriteFile(tmp, payload, 0o600); err != nil {
					continue
				}
				_ = os.Rename(tmp, targetPath)
			}
		}()

		const readers = 4
		const readsPerWorker = 15
		errCh := make(chan error, readers*readsPerWorker)
		var readWG sync.WaitGroup
		for range readers {
			readWG.Add(1)
			go func() {
				defer readWG.Done()
				for range readsPerWorker {
					snap, readErr := ReadTransferFile(ctx, targetPath)
					if readErr != nil {
						// Windows rename over an open target may transiently fail; on POSIX atomic rename never fails.
						if runtime.GOOS == "windows" {
							continue
						}
						errCh <- readErr
						return
					}
					switch snap.Manifest.ExportUUID {
					case uuidA:
						if snap.Digest != digestA || len(snap.Pellets) != 1 || snap.Pellets[0].Title != "Snapshot A" {
							errCh <- errors.New("snapshot A returned with mismatched digest or title")
							return
						}
					case uuidB:
						if snap.Digest != digestB || len(snap.Pellets) != 1 || snap.Pellets[0].Title != "Snapshot B" {
							errCh <- errors.New("snapshot B returned with mismatched digest or title")
							return
						}
					default:
						errCh <- errors.New("unexpected snapshot UUID")
						return
					}
				}
			}()
		}
		readWG.Wait()
		stop.Store(true)
		swapWG.Wait()
		close(errCh)

		for err := range errCh {
			t.Fatal(err)
		}
	})
}
