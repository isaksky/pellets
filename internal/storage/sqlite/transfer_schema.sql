CREATE TABLE manifest (
    singleton          INTEGER PRIMARY KEY CHECK (singleton = 1),
    export_uuid        TEXT    NOT NULL,
    format_version     INTEGER NOT NULL CHECK (format_version = 1),
    exported_at        TEXT    NOT NULL,
    source_code        TEXT    NOT NULL,
    selection_mode     TEXT    NOT NULL CHECK (selection_mode IN ('all', 'partial')),
    next_pellet_number INTEGER,

    CHECK (length(export_uuid) = 36),
    CHECK (exported_at <> ''),
    CHECK (length(source_code) BETWEEN 1 AND 12),
    CHECK (source_code = lower(source_code)),
    CHECK (source_code NOT GLOB '*[^a-z0-9-]*'),
    CHECK (substr(source_code, 1, 1) <> '-'),
    CHECK (substr(source_code, -1, 1) <> '-'),
    CHECK (
        (selection_mode = 'all' AND next_pellet_number IS NOT NULL AND next_pellet_number > 0)
        OR
        (selection_mode = 'partial' AND next_pellet_number IS NULL)
    )
) STRICT;

CREATE TABLE aliases (
    code TEXT PRIMARY KEY,

    CHECK (length(code) BETWEEN 1 AND 12),
    CHECK (code = lower(code)),
    CHECK (code NOT GLOB '*[^a-z0-9-]*'),
    CHECK (substr(code, 1, 1) <> '-'),
    CHECK (substr(code, -1, 1) <> '-')
) STRICT;

CREATE TABLE groups (
    group_key INTEGER PRIMARY KEY,
    name      TEXT    NOT NULL UNIQUE COLLATE BINARY,
    context   TEXT    NOT NULL DEFAULT '',

    CHECK (group_key > 0),
    CHECK (length(CAST(name AS BLOB)) > 0),
    CHECK (length(CAST(context AS BLOB)) <= 1048576)
) STRICT;

CREATE TABLE pellets (
    source_number    INTEGER PRIMARY KEY,
    group_key        INTEGER REFERENCES groups(group_key) ON DELETE RESTRICT,
    kind             TEXT    NOT NULL,
    title            TEXT    NOT NULL,
    description      TEXT    NOT NULL DEFAULT '',
    external_id      TEXT,
    model            TEXT,
    reasoning_effort TEXT,
    status           TEXT    NOT NULL,
    active_rank      INTEGER UNIQUE,
    review_removed   INTEGER NOT NULL DEFAULT 0,
    created_at       TEXT    NOT NULL,
    updated_at       TEXT    NOT NULL,
    completed_at     TEXT,

    CHECK (source_number > 0),
    CHECK (kind IN ('ordinary', 'review_checkpoint')),
    CHECK (trim(title) <> ''),
    CHECK (external_id IS NULL OR external_id <> ''),
    CHECK (model IS NULL OR (length(model) BETWEEN 1 AND 512 AND trim(model) = model)),
    CHECK (reasoning_effort IS NULL OR (length(reasoning_effort) BETWEEN 1 AND 128 AND trim(reasoning_effort) = reasoning_effort)),
    CHECK (status IN ('open', 'in_progress', 'closed', 'maybe_later')),
    CHECK (
        (status IN ('open', 'in_progress') AND active_rank IS NOT NULL AND active_rank > 0)
        OR
        (status IN ('closed', 'maybe_later') AND active_rank IS NULL)
    ),
    CHECK (review_removed IN (0, 1)),
    CHECK (review_removed = 0 OR (kind = 'review_checkpoint' AND status = 'maybe_later')),
    CHECK (created_at <> ''),
    CHECK (updated_at <> ''),
    CHECK (
        (status = 'closed' AND completed_at IS NOT NULL AND completed_at <> '')
        OR
        (status <> 'closed' AND completed_at IS NULL)
    )
) STRICT;

CREATE TABLE targets (
    checkpoint_number  INTEGER NOT NULL REFERENCES pellets(source_number) ON DELETE RESTRICT,
    ordinal            INTEGER NOT NULL,
    target_number      INTEGER NOT NULL,
    target_missing     INTEGER NOT NULL,
    selected_reference TEXT    NOT NULL,
    title              TEXT    NOT NULL,
    description        TEXT    NOT NULL DEFAULT '',
    external_id        TEXT,
    group_name         TEXT,

    PRIMARY KEY (checkpoint_number, target_number),
    UNIQUE (checkpoint_number, ordinal),
    CHECK (ordinal >= 0),
    CHECK (target_number > 0 AND target_number <> checkpoint_number),
    CHECK (target_missing IN (0, 1)),
    CHECK (selected_reference <> ''),
    CHECK (trim(title) <> ''),
    CHECK (external_id IS NULL OR external_id <> ''),
    CHECK (group_name IS NULL OR length(CAST(group_name AS BLOB)) > 0)
) STRICT;
