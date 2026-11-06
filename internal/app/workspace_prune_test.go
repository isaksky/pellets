package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"pellets/internal/domain"
	"pellets/internal/storage"
	"pellets/internal/storage/sqlite"
)

func TestPruneMissingWorkspaceProtections(t *testing.T) {
	for _, scenario := range []string{"missing", "present", "symlink", "parent_missing", "parent_missing_metadata", "unremoved_metadata", "repository_missing", "moved", "locked"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			database := Database{Root: root, Path: filepath.Join(root, "pellets.db")}
			db, err := sqlite.OpenProjectDatabase(ctx, database.Path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			rel := func(s string) domain.LocalPath { return domain.LocalPath{Value: s, Relative: true} }
			common := filepath.Join(root, "repo/.git")
			if err := os.MkdirAll(common, 0700); err != nil {
				t.Fatal(err)
			}
			_, _, err = db.RegisterProject(ctx, storage.ProjectRegistration{Code: "demo", GitCommonDir: rel("repo/.git"), WorkspaceRoot: rel("repo"), GitDir: rel("repo/.git")})
			if err != nil {
				t.Fatal(err)
			}
			linked := "linked"
			if scenario == "parent_missing" || scenario == "parent_missing_metadata" {
				linked = "absent/linked"
			}
			project, _, err := db.RegisterProject(ctx, storage.ProjectRegistration{Code: "demo", GitCommonDir: rel("repo/.git"), WorkspaceRoot: rel(linked), GitDir: rel("repo/.git/worktrees/linked")})
			if err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "parent_missing_metadata", "unremoved_metadata":
				gitdir := filepath.Join(common, "worktrees/linked")
				if err := os.MkdirAll(gitdir, 0700); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(gitdir, "gitdir"), []byte(filepath.Join(root, linked, ".git")+"\n"), 0600)
			case "locked":
				gitdir := filepath.Join(common, "worktrees/linked")
				if err := os.MkdirAll(gitdir, 0700); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(gitdir, "locked"), []byte("offline"), 0600)
			case "moved":
				gitdir := filepath.Join(common, "worktrees/linked")
				if err := os.MkdirAll(gitdir, 0700); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(gitdir, "gitdir"), []byte(filepath.Join(root, "elsewhere/.git")+"\n"), 0600)
			case "present":
				err = os.Mkdir(filepath.Join(root, linked), 0700)
			case "symlink":
				err = os.Symlink("absent", filepath.Join(root, linked))
			case "repository_missing":
				err = os.RemoveAll(common)
			}
			if err != nil {
				t.Fatal(err)
			}
			dry, err := PruneWorkspaces(ctx, database, project, db, true)
			if err != nil {
				t.Fatal(err)
			}
			expected := 0
			if scenario == "missing" || scenario == "parent_missing" || scenario == "unremoved_metadata" {
				expected = 1
			}
			if len(dry.Pruned) != expected {
				t.Fatalf("dry run: %+v", dry)
			}
			if scenario == "missing" || scenario == "parent_missing" || scenario == "unremoved_metadata" {
				if _, statErr := os.Stat(filepath.Join(root, "workspace-guards")); !os.IsNotExist(statErr) {
					t.Fatalf("dry run created guard files: %v", statErr)
				}
			}
			current, err := db.FindProjectByCode(ctx, "demo")
			if err != nil || len(current.Workspaces) != 2 {
				t.Fatalf("dry run mutated registration: %+v %v", current, err)
			}
			result, err := PruneWorkspaces(ctx, database, project, db, false)
			if err != nil || len(result.Pruned) != expected {
				t.Fatalf("prune: %+v %v", result, err)
			}
			current, err = db.FindProjectByCode(ctx, "demo")
			if err != nil || len(current.Workspaces) != 2-expected {
				t.Fatalf("registration: %+v %v", current, err)
			}
		})
	}
}
