-- Atomic portable SQLite import receipts, reserved numbers for imported purged
-- review targets, and safe import of removed review checkpoints.

CREATE TABLE transfer_import_receipts (
    receipt_id   INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id   INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    export_uuid  TEXT    NOT NULL CHECK (length(export_uuid) = 36),
    file_digest  TEXT    NOT NULL CHECK (length(file_digest) = 64),
    plan_token   TEXT    NOT NULL CHECK (length(plan_token) > 0),
    copy_again   INTEGER NOT NULL DEFAULT 0 CHECK (copy_again IN (0, 1)),
    options_json TEXT    NOT NULL CHECK (json_valid(options_json)),
    receipt_json TEXT    NOT NULL CHECK (json_valid(receipt_json)),
    imported_at  REAL    NOT NULL,
    UNIQUE (project_id, plan_token)
) STRICT;

CREATE INDEX transfer_import_receipts_project_uuid_idx
    ON transfer_import_receipts(project_id, export_uuid, receipt_id);

CREATE TRIGGER transfer_import_receipts_uuid_digest BEFORE INSERT ON transfer_import_receipts
WHEN EXISTS (
    SELECT 1 FROM transfer_import_receipts
    WHERE project_id = NEW.project_id
      AND export_uuid = NEW.export_uuid
      AND file_digest <> NEW.file_digest
)
BEGIN
    SELECT RAISE(ABORT, 'import receipt digest mismatch for export UUID');
END;

CREATE TRIGGER transfer_import_receipts_immutable BEFORE UPDATE ON transfer_import_receipts
BEGIN
    SELECT RAISE(ABORT, 'import receipts are immutable');
END;

-- Reserved unused pellet numbers for imported review checkpoint targets that
-- were already purged in the source project. No live pellet may occupy a
-- reserved number, and normal checkpoint creation still requires live ordinary
-- targets because it never inserts into this table.
CREATE TABLE transfer_reserved_target_numbers (
    project_id INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    number     INTEGER NOT NULL CHECK (number > 0),
    PRIMARY KEY (project_id, number)
) STRICT;

CREATE TRIGGER transfer_reserved_target_numbers_insert BEFORE INSERT ON transfer_reserved_target_numbers
WHEN EXISTS (
    SELECT 1 FROM pellets
    WHERE project_id = NEW.project_id
      AND number = NEW.number
)
OR NEW.number >= (
    SELECT next_pellet_number FROM projects
    WHERE project_id = NEW.project_id
)
BEGIN
    SELECT RAISE(ABORT, 'reserved target number must be unused and below next_pellet_number');
END;

CREATE TRIGGER transfer_reserved_target_numbers_immutable BEFORE UPDATE ON transfer_reserved_target_numbers
BEGIN
    SELECT RAISE(ABORT, 'reserved target numbers are immutable');
END;

CREATE TRIGGER pellets_not_reserved_number BEFORE INSERT ON pellets
WHEN EXISTS (
    SELECT 1 FROM transfer_reserved_target_numbers
    WHERE project_id = NEW.project_id
      AND number = NEW.number
)
BEGIN
    SELECT RAISE(ABORT, 'pellet number is reserved for a missing review target');
END;

CREATE TRIGGER pellets_not_reserved_number_update BEFORE UPDATE OF project_id, number ON pellets
WHEN EXISTS (
    SELECT 1 FROM transfer_reserved_target_numbers
    WHERE project_id = NEW.project_id
      AND number = NEW.number
)
BEGIN
    SELECT RAISE(ABORT, 'pellet number is reserved for a missing review target');
END;

DROP TRIGGER review_checkpoint_target_kind;
CREATE TRIGGER review_checkpoint_target_kind BEFORE INSERT ON review_checkpoint_targets
WHEN NOT EXISTS (
    SELECT 1 FROM pellets
    WHERE project_id = NEW.project_id
      AND number = NEW.checkpoint_number
      AND kind = 'review_checkpoint'
)
OR (
    NOT EXISTS (
        SELECT 1 FROM pellets
        WHERE project_id = NEW.project_id
          AND number = NEW.target_number
          AND kind = 'ordinary'
    )
    AND NOT EXISTS (
        SELECT 1 FROM transfer_reserved_target_numbers
        WHERE project_id = NEW.project_id
          AND number = NEW.target_number
    )
)
BEGIN
    SELECT RAISE(ABORT, 'review requires ordinary targets in the same project');
END;

-- Allow imported removed review checkpoints (maybe_later, unowned, tail
-- restore sentinel) to record their removal state at implementation_revision 1
-- without creating synthetic open->deferred transitions or source undo anchors.
DROP TRIGGER review_checkpoint_removal_kind;
CREATE TRIGGER review_checkpoint_removal_kind BEFORE INSERT ON review_checkpoint_removals
WHEN NOT EXISTS (
    SELECT 1 FROM pellets
    WHERE project_id = NEW.project_id
      AND number = NEW.checkpoint_number
      AND kind = 'review_checkpoint'
      AND workspace_id IS NULL
      AND (
          status = 'open'
          OR (
              status = 'maybe_later'
              AND NEW.previous_number IS NULL
              AND NEW.next_number IS NULL
              AND NEW.original_priority = 9223372036854775807
          )
      )
)
BEGIN
    SELECT RAISE(ABORT, 'only open unowned checkpoints may be removed');
END;
