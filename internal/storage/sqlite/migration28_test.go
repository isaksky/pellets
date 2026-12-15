package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"pellets/internal/domain"
)

// A v27 database with every retired execution, planning, routing and review
// record type, plus a checkpoint whose purged target retained run evidence.
func seedRemovedExecutionRecords(t *testing.T, db *sql.DB) {
	t.Helper()
	mustInsertProjectAndWorkspace(t, db, 1, 1, "one", "one")
	complete := float64(2)
	mustInsertPellet(t, db, 1, 1, "closed", nil, nil, &complete)
	mustInsertPellet(t, db, 1, 2, "open", nil, intPtr(1024), nil)
	mustInsertPellet(t, db, 1, 4, "closed", nil, nil, &complete)
	mustInsertPellet(t, db, 1, 5, "in_progress", intPtr(1), intPtr(3072), nil)
	mustExec(t, db, `
 INSERT INTO pellets(project_id,number,title,kind,priority,created_at,updated_at) VALUES(1,3,'review','review_checkpoint',2048,1,1);
 INSERT INTO review_checkpoint_targets(project_id,checkpoint_number,target_number,ordinal,selected_reference,title,description)
 VALUES(1,3,1,0,'one-1','first',''),(1,3,2,1,'one-2','second',''),(1,3,4,2,'one-4','purged','');
 INSERT INTO review_checkpoint_scope_history(project_id,checkpoint_number,implementation_revision,scope_json,captured_at)
 VALUES(1,3,1,'{"version":1,"ready":false,"targets":[]}',1);
 INSERT INTO execution_runs(project_id,workspace_id,pellet_number,attempt,mode,settings_json,starting_head,pellet_title,pellet_description,phase,state,outcome,revision,created_at,updated_at,finished_at,implementation_revision)
 VALUES(1,1,5,1,'run_one','{}','`+strings.Repeat("a", 40)+`','pellet','','implementation','interrupted','unknown',1,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z',1);
 INSERT INTO execution_run_activity(run_id,revision,at,phase,state,summary,operation) VALUES(1,1,'2026-01-01T00:00:00Z','implementation','interrupted','old','');
 INSERT INTO execution_changes(run_id,from_revision,to_revision,old_json,new_json) VALUES(1,1,2,'{}','{}');
 INSERT INTO checkpoint_triage(project_id,checkpoint_number,implementation_revision,review_result_json,review_thread_id,review_turn_id) VALUES(1,3,1,'{}','thread','turn');
 INSERT INTO checkpoint_finding_assessments VALUES(1,3,1,printf('%064d',0),0,'{}');
 INSERT INTO planning_chats(project_id,request_id,request_fingerprint,revision,state_json,created_at,updated_at) VALUES(1,'chat',printf('%064d',0),1,'{}',1,1);
 INSERT INTO planning_draft_creations VALUES(1,1,'draft',2,'{}','{}');
 INSERT INTO project_group_routing(project_id) VALUES(1);
 INSERT INTO workspace_group_assignments(workspace_id,project_id,mode,include_ungrouped,groups_json) VALUES(1,1,'explicit',1,'[]');
 INSERT INTO workspace_run_settings(workspace_id,model,created_at,updated_at) VALUES(1,'model',1,1);
 INSERT INTO settings(key,value) VALUES('theme','icy'),('navigation_visible','false'),('navigation_width','200'),
  ('execution_visible','true'),('execution_width','400'),('right_panel_tab','plan'),('execution_mode','watch'),('skip_new_chat_confirmation','true');
 DELETE FROM pellets WHERE project_id=1 AND number=4;
 UPDATE review_checkpoint_targets SET purged_evidence_run_id=1 WHERE checkpoint_number=3 AND target_number=4;
 UPDATE pellets SET created_at=2460000,updated_at=2460000,completed_at=CASE WHEN status='closed' THEN 2460000 END;
 INSERT INTO pellets_fts(rowid,title,description,external_id) SELECT rowid,title,description,external_id FROM pellets;`)
}

func TestRemoveServerExecutionMigrationDropsRetiredRecords(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "v27.db")
	db, err := openWithMigrations(ctx, path, migrations[:27])
	if err != nil {
		t.Fatal(err)
	}
	seedRemovedExecutionRecords(t, db)
	targets := `SELECT project_id,checkpoint_number,target_number,ordinal,selected_reference,title,description,external_id,group_id FROM review_checkpoint_targets ORDER BY target_number`
	beforeTargets := groupMigrationRows(t, db, targets)
	beforePellets := groupMigrationRows(t, db, `SELECT * FROM pellets ORDER BY number`)
	beforeHistory := groupMigrationRows(t, db, `SELECT * FROM review_checkpoint_scope_history`)
	db.Close()

	upgraded := openTestDatabase(t, path)
	defer upgraded.Close()
	assertPragmaInt(t, upgraded, "user_version", LatestSchemaVersion)
	for _, table := range []string{"execution_runs", "execution_run_activity", "execution_changes", "checkpoint_triage", "checkpoint_finding_assessments", "planning_chats", "planning_draft_creations", "model_catalog", "project_group_routing", "workspace_group_assignments", "workspace_run_settings"} {
		assertQueryInt(t, upgraded, `SELECT count(*) FROM sqlite_schema WHERE name='`+table+`'`, 0)
	}
	assertQueryInt(t, upgraded, `SELECT count(*) FROM sqlite_sequence WHERE name IN ('execution_runs','planning_chats')`, 0)
	assertQueryInt(t, upgraded, `SELECT count(*) FROM pragma_table_info('review_checkpoint_targets') WHERE name='purged_evidence_run_id'`, 0)
	if got := groupMigrationRows(t, upgraded, targets); got != beforeTargets {
		t.Fatalf("checkpoint scope changed:\nbefore=%s\nafter=%s", beforeTargets, got)
	}
	if got := groupMigrationRows(t, upgraded, `SELECT * FROM pellets ORDER BY number`); got != beforePellets {
		t.Fatal("migration rewrote pellets")
	}
	if got := groupMigrationRows(t, upgraded, `SELECT * FROM review_checkpoint_scope_history`); got != beforeHistory {
		t.Fatal("migration rewrote scope history")
	}
	if got := groupMigrationRows(t, upgraded, `SELECT target_number,reason FROM review_checkpoint_readiness ORDER BY target_number`); got != `[[1,"ready"],[2,"target_incomplete"],[4,"target_missing"]]` {
		t.Fatalf("readiness: %s", got)
	}
	if got := groupMigrationRows(t, upgraded, `SELECT key,value FROM settings ORDER BY key`); got != `[["navigation_visible","false"],["navigation_width","200"],["theme","icy"]]` {
		t.Fatalf("settings: %s", got)
	}
	assertQueryInt(t, upgraded, `SELECT count(*) FROM pragma_foreign_key_check`, 0)
	if _, err := upgraded.Exec(`UPDATE review_checkpoint_targets SET title='changed'`); err == nil {
		t.Fatal("checkpoint scope became mutable")
	}
	upgraded.Close()

	// The rebuilt scope still drives the repository's readiness rule: closing
	// the last incomplete target makes the review claimable.
	repo, err := OpenPelletRepository(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	p, err := loadPellet(ctx, repo.db, 1, 3)
	if err != nil || p.Checkpoint == nil || p.Checkpoint.Ready || len(p.Checkpoint.Targets) != 3 {
		t.Fatalf("checkpoint after migration: %+v %v", p.Checkpoint, err)
	}
	mustExec(t, repo.db, `UPDATE pellets SET status='closed',priority=NULL,completed_at=2460001,updated_at=2460001 WHERE project_id=1 AND number=2`)
	p, err = loadPellet(ctx, repo.db, 1, 3)
	if err != nil || !p.Checkpoint.Ready || p.Kind != domain.PelletReviewCheckpoint {
		t.Fatalf("closed and purged targets did not make the review ready: %+v %v", p.Checkpoint, err)
	}
}

func TestRemoveServerExecutionMigrationFailureRollsBack(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rollback.db")
	db, err := openWithMigrations(ctx, path, migrations[:27])
	if err != nil {
		t.Fatal(err)
	}
	seedRemovedExecutionRecords(t, db)
	db.Close()
	sequence := append([]migration(nil), migrations...)
	sequence[27].assert = func(context.Context, *sql.Conn) error { return errors.New("injected") }
	if _, err := openWithMigrations(ctx, path, sequence); err == nil {
		t.Fatal("failed migration committed")
	}
	raw := openRawDatabase(t, path)
	defer raw.Close()
	assertPragmaInt(t, raw, "user_version", 27)
	assertQueryInt(t, raw, `SELECT count(*) FROM execution_runs`, 1)
	assertQueryInt(t, raw, `SELECT count(*) FROM settings`, 8)
	assertQueryInt(t, raw, `SELECT count(*) FROM pragma_table_info('review_checkpoint_targets') WHERE name='purged_evidence_run_id'`, 1)
}
