-- Server-side Codex execution, planning chats and checkpoint review runs are
-- removed. Their durable records are dropped. Review checkpoints remain as an
-- ordinary claimable pellet kind whose readiness depends only on target status.
PRAGMA defer_foreign_keys = ON;

DROP TRIGGER review_checkpoint_preserve_purged_evidence;
DROP VIEW review_checkpoint_readiness;

-- Scope edits and reopening still advance the checkpoint generation; there is
-- no longer an execution journal to receive live edits.
DROP TRIGGER pellets_implementation_revision;
CREATE TRIGGER pellets_implementation_revision AFTER UPDATE OF title, description, external_id, group_id, status ON pellets
WHEN NEW.title IS NOT OLD.title OR NEW.description IS NOT OLD.description
  OR NEW.external_id IS NOT OLD.external_id OR NEW.group_id IS NOT OLD.group_id
  OR (NEW.status IS NOT OLD.status AND (NEW.status IN ('open', 'maybe_later')))
BEGIN
    UPDATE pellets SET implementation_revision = OLD.implementation_revision + 1
    WHERE project_id = NEW.project_id AND number = NEW.number;
END;

-- Rebuild the scope snapshot without its reference to retained run evidence.
CREATE TABLE review_checkpoint_targets_v28 (
    project_id INTEGER NOT NULL,
    checkpoint_number INTEGER NOT NULL,
    target_number INTEGER NOT NULL CHECK (target_number > 0 AND target_number <> checkpoint_number),
    ordinal INTEGER NOT NULL CHECK (ordinal >= 0),
    selected_reference TEXT NOT NULL,
    title TEXT NOT NULL,
    description TEXT NOT NULL,
    external_id TEXT,
    group_id TEXT,
    PRIMARY KEY (project_id, checkpoint_number, target_number),
    UNIQUE (project_id, checkpoint_number, ordinal),
    FOREIGN KEY (project_id, checkpoint_number) REFERENCES pellets(project_id, number) ON DELETE CASCADE
) STRICT;
INSERT INTO review_checkpoint_targets_v28
SELECT project_id, checkpoint_number, target_number, ordinal, selected_reference,
    title, description, external_id, group_id
FROM review_checkpoint_targets;
DROP TABLE review_checkpoint_targets;
ALTER TABLE review_checkpoint_targets_v28 RENAME TO review_checkpoint_targets;
-- No target FK: purging a closed target must retain its selected scope.
CREATE TRIGGER review_checkpoint_target_kind BEFORE INSERT ON review_checkpoint_targets
WHEN NOT EXISTS (SELECT 1 FROM pellets WHERE project_id=NEW.project_id AND number=NEW.checkpoint_number AND kind='review_checkpoint')
  OR NOT EXISTS (SELECT 1 FROM pellets WHERE project_id=NEW.project_id AND number=NEW.target_number AND kind='ordinary')
BEGIN SELECT RAISE(ABORT, 'review requires ordinary targets in the same project'); END;
CREATE TRIGGER review_checkpoint_targets_immutable BEFORE UPDATE OF
    project_id, checkpoint_number, target_number, ordinal, selected_reference,
    title, description, external_id, group_id ON review_checkpoint_targets
BEGIN SELECT RAISE(ABORT, 'review target scope is immutable'); END;

DROP TABLE execution_changes;
DROP TABLE execution_run_activity;
DROP TABLE checkpoint_finding_assessments;
DROP TABLE checkpoint_triage;
DROP TABLE execution_runs;
DROP TABLE planning_draft_creations;
DROP TABLE planning_chats;
DROP TABLE model_catalog;
DROP TABLE workspace_group_assignments;
DROP TABLE project_group_routing;
DROP TABLE workspace_run_settings;

-- Purge deletes only closed pellets, so a missing target was completed.
CREATE VIEW review_checkpoint_readiness AS
SELECT t.*, target.status AS target_status,
    target.title AS target_title, target.description AS target_description,
    CASE WHEN target.number IS NULL THEN 'target_missing'
         WHEN target.status <> 'closed' THEN 'target_incomplete'
         ELSE 'ready' END AS reason
FROM review_checkpoint_targets t
LEFT JOIN pellets target ON target.project_id=t.project_id AND target.number=t.target_number;

DELETE FROM settings WHERE key NOT IN ('theme', 'navigation_visible', 'navigation_width');
