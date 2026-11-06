package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func TestPruneWorkspaceIdentityAndReRegistration(t *testing.T) {
	ctx := context.Background()
	db, err := OpenProjectDatabase(ctx, filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	reg := projectRegistration("demo", "repo/.git", "linked", "repo/.git/worktrees/linked")
	p, _, err := db.RegisterProject(ctx, reg)
	if err != nil {
		t.Fatal(err)
	}
	w := p.Workspaces[0]
	stale := w
	stale.RootPath.Value = "wrong"
	if reason, err := db.PruneWorkspace(ctx, stale, false); err != nil || reason != "workspace_changed" {
		t.Fatalf("stale: %s %v", reason, err)
	}
	if reason, err := db.PruneWorkspace(ctx, w, false); err != nil || reason != "" {
		t.Fatalf("prune: %s %v", reason, err)
	}
	assertQueryInt(t, db.db, "SELECT COUNT(*) FROM project_workspaces", 1)
	if _, err := db.ResolveProjectWorkspace(ctx, reg.GitCommonDir, reg.WorkspaceRoot, reg.GitDir); domain.PublicError(err).Code != "workspace_not_registered" {
		t.Fatalf("pruned resolved: %v", err)
	}
	if err := ensureStoredProjectWorkspace(ctx, db.db, storage.ResolvedProject{Project: p, Workspace: w}); err == nil {
		t.Fatal("stale registration accepted")
	}
	p, _, err = db.RegisterProject(ctx, reg)
	if err != nil || len(p.Workspaces) != 1 || p.Workspaces[0].ID != w.ID {
		t.Fatalf("re-registration: %+v %v", p, err)
	}
}
func TestPruneWorkspaceBlocksOwnership(t *testing.T) {
	ctx := context.Background()
	f := newPelletRepositoryFixture(t)
	q := f.open(t)
	defer q.Close()
	db := &ProjectDatabase{db: q.db}
	p := transitionReviewTest(t, q, f.linked, addOrdinary(t, q, f.main, "owned"), storage.PelletStart)
	w := f.linked.Workspace
	if reason, err := db.PruneWorkspace(ctx, w, false); err != nil || reason != "work_or_recovery_pending" {
		t.Fatalf("owned: %s %v", reason, err)
	}
	transitionReviewTest(t, q, f.linked, p, storage.PelletRelease)
	if reason, err := db.PruneWorkspace(ctx, w, false); err != nil || reason != "" {
		t.Fatalf("released: %s %v", reason, err)
	}
}
