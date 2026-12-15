# Data Model

SQLite is authoritative for logical projects, their registered workspaces, pellets, review checkpoint scopes, project groups, memories, and presentation settings. FTS5 tables are derived indexes and can always be rebuilt.

This model intentionally contains no dependency, edge, epic, tag, task-note, task-event, agent, PID, session, claim, lease, heartbeat, expiry, assignment-history, or vector table. A workspace row is a Git worktree coordination identity, not an agent or security principal. Groups hold shared Markdown context and optional pellet membership; they are not epics or a dependency mechanism. Memory is documented separately in [memory.md](memory.md); CLI behavior is in [cli-spec.md](cli-spec.md).

## Terminology and identity

- A **database root** is the directory containing `.pellets/`.
- A **repository** is one Git repository, identified locally by Git's common directory.
- A **logical project** is that repository's shared Pellets queue, code, numbering, ordering, groups, external IDs, search, and memories.
- A **worktree** is Git's main work tree or one linked worktree.
- A **workspace** is one worktree registered to a logical project, identified by its worktree root and worktree-specific Git directory.
- A **canonical project code** is the current unique 1–12 character lowercase code such as `foo` emitted for a project.
- A **project-code redirect** reserves a former code and maps it directly to a stable `project_id`.
- A **pellet number** is a positive integer allocated monotonically within one project.
- A **pellet reference** combines them, for example `foo-123`.
- A **priority** is an actionable pellet’s unique integer order within its project. Lower comes first. Closed and deferred pellets have no priority.
- A **group** is a persistent project record with stable identity, a unique case-sensitive name, and revisioned raw Markdown context. A pellet optionally belongs to one group; existing filters and JSON fields retain the exact group name.

References split at the final hyphen, so `foo-bar-123` means project code `foo-bar` and pellet number `123`. Numbers use canonical decimal without leading zeros. A reference may use either the current canonical code or one of that project's direct redirects. Successful output always uses the current canonical code, so after renaming `foo` to `bar`, both `foo-123` and `bar-123` resolve to and emit `bar-123`. Purged pellet numbers are never reused.

## Proposed schema

The schema below is normative in shape. Migration files may differ in formatting.

```sql
PRAGMA foreign_keys = ON;
PRAGMA trusted_schema = OFF;

CREATE TABLE application_metadata (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

CREATE TABLE projects (
    project_id              INTEGER PRIMARY KEY,
    code                    TEXT NOT NULL UNIQUE,
    git_common_dir          TEXT NOT NULL,
    git_common_dir_relative INTEGER NOT NULL,
    next_pellet_number      INTEGER NOT NULL DEFAULT 1,
    created_at              REAL NOT NULL,
    updated_at              REAL NOT NULL,

    UNIQUE (git_common_dir_relative, git_common_dir),
    CHECK (length(code) BETWEEN 1 AND 12),
    CHECK (code = lower(code)),
    CHECK (code NOT GLOB '*[^a-z0-9-]*'),
    CHECK (substr(code, 1, 1) <> '-'),
    CHECK (substr(code, -1, 1) <> '-'),
    CHECK (git_common_dir <> ''),
    CHECK (git_common_dir_relative IN (0, 1)),
    CHECK (next_pellet_number > 0),
    CHECK (updated_at >= created_at)
) STRICT;

CREATE TABLE project_code_redirects (
    code       TEXT PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL,

    CHECK (length(code) BETWEEN 1 AND 12),
    CHECK (code = lower(code)),
    CHECK (code NOT GLOB '*[^a-z0-9-]*'),
    CHECK (substr(code, 1, 1) <> '-'),
    CHECK (substr(code, -1, 1) <> '-'),
    CHECK (updated_at >= created_at)
) STRICT;

CREATE INDEX project_code_redirects_project_idx
    ON project_code_redirects(project_id, code);

-- Insert/update triggers on both projects and project_code_redirects reject a
-- code that exists in the other table, keeping one unambiguous namespace.

CREATE TABLE project_workspaces (
    workspace_id       INTEGER PRIMARY KEY,
    project_id         INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE RESTRICT,
    root_path          TEXT NOT NULL,
    root_path_relative INTEGER NOT NULL,
    git_dir            TEXT NOT NULL,
    git_dir_relative   INTEGER NOT NULL,
    created_at         REAL NOT NULL,
    updated_at         REAL NOT NULL,

    UNIQUE (project_id, workspace_id),
    UNIQUE (root_path_relative, root_path),
    UNIQUE (git_dir_relative, git_dir),
    CHECK (root_path <> ''),
    CHECK (git_dir <> ''),
    CHECK (root_path_relative IN (0, 1)),
    CHECK (git_dir_relative IN (0, 1)),
    CHECK (updated_at >= created_at)
) STRICT;

CREATE TABLE groups (
    group_id INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE RESTRICT,
    name TEXT NOT NULL COLLATE BINARY CHECK(length(CAST(name AS BLOB)) > 0),
    context TEXT NOT NULL DEFAULT '' CHECK(length(CAST(context AS BLOB)) <= 1048576),
    revision INTEGER NOT NULL DEFAULT 1 CHECK(revision > 0),
    created_at REAL NOT NULL,
    updated_at REAL NOT NULL CHECK(updated_at >= created_at),
    UNIQUE(project_id, name)
) STRICT;

CREATE TABLE pellets (
    rowid        INTEGER PRIMARY KEY,
    project_id   INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE RESTRICT,
    workspace_id INTEGER,
    number       INTEGER NOT NULL,
    title        TEXT NOT NULL,
    description  TEXT NOT NULL DEFAULT '',
    external_id  TEXT,
    group_id     TEXT, -- synchronized current name for existing consumers
    group_record_id INTEGER REFERENCES groups(group_id) ON DELETE RESTRICT,
    status       TEXT NOT NULL DEFAULT 'open',
    priority     INTEGER,
    created_at   REAL NOT NULL,
    updated_at   REAL NOT NULL,
    completed_at REAL,
    kind         TEXT NOT NULL DEFAULT 'ordinary',
    implementation_revision INTEGER NOT NULL DEFAULT 1,
    model TEXT,
    reasoning_effort TEXT,

    UNIQUE (project_id, number),
    FOREIGN KEY (project_id, workspace_id)
        REFERENCES project_workspaces(project_id, workspace_id) ON DELETE RESTRICT,
    CHECK (number > 0),
    CHECK (trim(title) <> ''),
    CHECK (external_id IS NULL OR external_id <> ''),
    CHECK (group_id IS NULL OR group_id <> ''),
    CHECK (kind IN ('ordinary', 'review_checkpoint')),
    CHECK (implementation_revision > 0),
    CHECK (model IS NULL OR (length(model) BETWEEN 1 AND 512 AND trim(model) = model)),
    CHECK (reasoning_effort IS NULL OR (length(reasoning_effort) BETWEEN 1 AND 128 AND trim(reasoning_effort) = reasoning_effort)),
    CHECK (status IN ('open', 'in_progress', 'closed', 'maybe_later')),
    CHECK (
        (status = 'in_progress' AND workspace_id IS NOT NULL)
        OR
        (status <> 'in_progress' AND workspace_id IS NULL)
    ),
    CHECK (
        (status IN ('open', 'in_progress') AND priority IS NOT NULL AND priority > 0)
        OR
        (status IN ('closed', 'maybe_later') AND priority IS NULL)
    ),
    CHECK (updated_at >= created_at),
    CHECK (
        (status = 'closed' AND completed_at IS NOT NULL AND completed_at >= created_at)
        OR
        (status <> 'closed' AND completed_at IS NULL)
    )
) STRICT;

CREATE UNIQUE INDEX pellets_workspace_in_progress_idx
    ON pellets(workspace_id)
    WHERE status = 'in_progress';

CREATE UNIQUE INDEX pellets_active_priority_idx
    ON pellets(project_id, priority)
    WHERE priority IS NOT NULL;

CREATE INDEX pellets_closed_completed_idx
    ON pellets(project_id, completed_at)
    WHERE status = 'closed';

CREATE TABLE memories (
    memory_id   INTEGER PRIMARY KEY AUTOINCREMENT,
    project_id  INTEGER NOT NULL REFERENCES projects(project_id) ON DELETE RESTRICT,
    text        TEXT NOT NULL,
    created_by  TEXT NOT NULL,
    approved_at REAL,
    created_at  REAL NOT NULL,
    updated_at  REAL NOT NULL,

    CHECK (trim(text) <> ''),
    CHECK (created_by IN ('agent', 'human')),
    CHECK (created_by <> 'human' OR approved_at IS NOT NULL),
    CHECK (approved_at IS NULL OR approved_at >= created_at),
    CHECK (updated_at >= created_at)
) STRICT;

CREATE INDEX memories_project_approval_idx
    ON memories(project_id, approved_at, memory_id);
```

`pellets.rowid` is a database-internal surrogate used by SQLite and FTS. It is never shown as the public pellet ID.

`memories.memory_id` is a database-local, user-visible identity for a removable record. Under [SQLite's `AUTOINCREMENT` allocation rules](https://sqlite.org/autoinc.html), an automatically allocated ID from a committed row is never assigned to a different memory after removal. SQLite may leave gaps, and an allocation rolled back before commit may be reused. `groups.group_id` uses the same non-reuse guarantee for stable group identity. Internal `pellets.rowid` and unrelated keys remain plain `INTEGER PRIMARY KEY` columns.

## Pellet model preferences

Migration 25 adds nullable `pellets.model` and `pellets.reasoning_effort`.
They are free-text preferences for whichever agent or orchestrator works on the
pellet; `NULL` means "use the agent's default". Identifiers are open-ended,
nonempty trimmed UTF-8 without control characters, bounded to 512 bytes for
model and 128 for effort. Pellets never validates them against a model list.

Preferences participate in complete-row edit versions and creation fingerprints.
Changing them updates `updated_at` but does not change `implementation_revision`
or checkpoint readiness.

## Persistent project groups

[Migration 21](../internal/storage/sqlite/migrations/0021_project_groups.sql)
is the normative group schema and synchronization contract. `groups.group_id`
is a stable database identity; the same name in two projects identifies two
different records. Names use binary, case-sensitive equality, with no trimming,
case folding, or Unicode normalization. New names must be nonempty valid UTF-8.
There is no new name-size restriction on existing pellet workflows.

`pellets.group_record_id` is the nullable foreign key for membership. The older,
misnamed `pellets.group_id` TEXT column is a synchronized projection of the
current name, retained for exact filters, JSON names, and existing scope guards.
Database triggers materialize a group for every name-based pellet create/edit,
and check that membership IDs match both project and name.
Rename uses the stable ID to update that projection. Ungrouped means both
columns are NULL; no group row represents it. Membership changes, pellet lifecycle
changes, and purging the last member never delete a group or its context; only
an explicit group delete or prune does.

Migration 21 imported all distinct names from every pellet status and the
then-existing workspace assignments. It preserved exact name bytes, pellet
revisions and timestamps. Imported groups start at revision 1 with empty
context. No group is inferred from a checkpoint capture or request receipt.

The shared `GroupManager`, web application methods, and storage `GroupRepository`
provide create, list, read by ID, context edit, and rename. `GroupManager` and
`GroupRepository` also provide delete and prune, which the browser does not
expose. Create is idempotent
by exact project/name, returns existing context unchanged, and permits an empty
group before any pellet is added. Unique constraints plus the writer transaction
make concurrent explicit and implicit creators converge. The web group list
includes persistent empty groups, with an ungrouped option only when ungrouped
pellets exist.

Context is raw Markdown, including an empty string, with a **1 MiB (1,048,576
UTF-8 bytes)** maximum. Writes reject invalid UTF-8 and oversized values; they do
not truncate, render, normalize line endings, or sanitize the stored source.

Use it for shared goals, terminology, architecture decisions, constraints, and
examples; specific work and acceptance criteria stay in each pellet. Markdown
headings help organize long documents. Mermaid fences are optional illustrations,
with essential meaning retained in text, and confer no permissions.
Shared context adds no dependency, epic, or authorization mechanism.

Context edits and renames require the last observed positive group revision.
Stale writes return `group_revision_conflict`, including the current revision.
Successful context saves and name changes increment it; a rename to the same
name is a checked no-op. Creation time stays fixed and update time never moves
backwards. A name collision returns `group_name_conflict`; groups never merge.

Rename atomically preserves identity, context, status, ownership, priority, and
membership. Context edits do not rewrite pellets or their implementation
revisions. CLI `next`, `start-next`, `start`, and `show` deliver
the current group ID, name, revision, and full context automatically with the
pellet; `list` and `search` intentionally omit documents. Independent group
inspection and management use `pl --json group` commands.

Delete and prune permanently remove group rows, including context, inside one
immediate transaction. A group is removable only when no pellet references it
through `group_record_id`, in any status; delete reports `group_not_empty` with
per-status member counts rather than ungrouping members, so closed records and
checkpoint scope are never rewritten. The `ON DELETE RESTRICT` foreign key
independently enforces this. Delete compares the observed revision like edits;
a confirmed prune compares the complete previewed ID/revision set and returns
`confirmation_changed` if it differs. Dry runs take the same lock and checks,
then roll back. `AUTOINCREMENT` keeps deleted IDs from being reused. Checkpoint
targets and receipts capture names, not group IDs, and are unaffected.

### Compatibility with captured names

Names remain exact values, not redirects. Existing CLI filters and browser URLs
retain their literal name. After a rename an old-name filter no longer selects
the renamed group. A new explicit create/edit using that old name can create a
separate empty-context group; creation receipts are never silently retargeted to
the renamed identity. Add-request replay returns its original
snapshot (older receipts may omit `GroupID`); read the pellet for current state.

Rename preserves checkpoint target snapshots, scope history, and request
receipts byte for byte. Updating a member's current name uses the existing
implementation-revision trigger. Ownership never transfers, and no capture is
broadened or changed into an alias.

## Projects and workspaces

`projects.git_common_dir` is the repository-sameness key. `project_workspaces` is the authoritative workspace relation; its globally unique root and Git-directory identities prevent one worktree from attaching to two projects. Composite uniqueness on `(project_id, workspace_id)` supports the pellet composite foreign key, which makes cross-project workspace ownership impossible even when application checks are bypassed.

Each path has a companion `*_relative` flag. A relative slash-normalized value is interpreted from the database root. A Git location outside that root is stored as a normalized absolute path. On platforms with case-insensitive path identity, normalization folds case before comparison. Paths are local diagnostics, not portable repository IDs. Automatic bootstrap updates a moved workspace only after an outside-transaction check establishes that its old root is absent; a live duplicate conflicts. Removed worktrees remain registered until explicit `workspace prune`; an owned in-progress pellet prevents pruning. A `pruned` marker removes eligible missing checkouts from registration lists while retaining historical workspace IDs, paths, and foreign keys. There is no automatic cleanup.

Project-code allocation occurs in the same immediate transaction as logical-project and initial-workspace insertion. An existing `git_common_dir` row always wins and supplies its current canonical code. A new repository tries the documented normalized-name candidate, then deterministic identity-hash candidates while checking both canonical codes and redirects inside that transaction. Cross-table triggers enforce the same unified namespace for direct SQL and concurrent writers. Concurrent first commands for the same common-directory identity therefore converge on one project/code, while distinct identities cannot commit one code or a project without its initial workspace.

`project_code_redirects.project_id` targets the stable project row rather than another code, so redirects cannot form chains. Resolution performs one canonical-or-redirect lookup and never recursively follows codes. A rename uses one `BEGIN IMMEDIATE` transaction: it revalidates the complete planned conflict set, optionally deletes only explicitly confirmed foreign redirect rows, promotes an owned redirect when applicable, changes `projects.code`, and stores the former canonical code as a direct redirect. Any failure rolls back every one of those writes without changing the stable project ID, project-local pellet numbers, workspaces, pellets, or memories.

Canonical codes owned by another project are hard conflicts and cannot be deleted by rename. A foreign redirect remains reserved unless the caller confirms the exact displayed conflict set; if that set changes before the transaction obtains the lock, the rename fails write-free. Renaming to the existing canonical code is idempotent, while renaming to a redirect already owned by the project safely swaps which code is canonical. Deleting a project is prevented while its restricted child records exist; once those records are removed and the project row can be deleted, `ON DELETE CASCADE` removes its redirects rather than leaving dangling rows. Purging closed pellets never deletes projects or redirects.

`pellets.group_record_id` is the optional stable group relation. The synchronized `pellets.group_id` name remains available to existing consumers; the same group may contain pellets with different external IDs. Group names have no identity across projects. See [persistent project groups](#persistent-project-groups) for rename and historical-capture compatibility.

Only `open` and `in_progress` pellets participate in the shared project queue and therefore have positive project-unique priority. Exactly `in_progress` pellets have a workspace owner. `open`, `closed`, and `maybe_later` pellets have `NULL` workspace ownership; `closed` and `maybe_later` also have `NULL` priority. There is no temporary negative-priority or stale-owner state.

Known application metadata keys are `database_id` (a randomly generated UUID), `created_at_julian`, and `product` (`pellets`). Unknown keys must be preserved by migrations. Schema versioning belongs exclusively in SQLite's application-owned `PRAGMA user_version`, not in this table or another application table.

## FTS5 indexes

Use external-content FTS tables so text is stored once in authoritative tables:

```sql
CREATE VIRTUAL TABLE pellets_fts USING fts5(
    title,
    description,
    external_id,
    content = 'pellets',
    content_rowid = 'rowid',
    tokenize = "unicode61 tokenchars '-_'"
);

CREATE VIRTUAL TABLE memories_fts USING fts5(
    text,
    content = 'memories',
    content_rowid = 'memory_id',
    tokenize = "unicode61 tokenchars '-_'"
);
```

The SQLite storage implementation maintains FTS rows explicitly in the same transaction as authoritative writes. Do not use database triggers: current SQLite hardening can reject virtual-table writes from triggers when `trusted_schema` is disabled, and explicit maintenance keeps this boundary visible in the storage package.

Insert new content directly. Before deleting or replacing authoritative text, send FTS5 its special delete record using the old column values, then insert the new values when applicable:

```sql
INSERT INTO pellets_fts(rowid, title, description, external_id)
VALUES (:rowid, :title, :description, :external_id);

INSERT INTO pellets_fts(pellets_fts, rowid, title, description, external_id)
VALUES ('delete', :rowid, :old_title, :old_description, :old_external_id);

INSERT INTO memories_fts(rowid, text)
VALUES (:memory_id, :text);

INSERT INTO memories_fts(memories_fts, rowid, text)
VALUES ('delete', :memory_id, :old_text);
```

Only title, description, and external-ID edits touch pellet FTS. Group and external-ID filters are relational predicates; v1 adds no dedicated indexes for them until measurements justify the write cost. Changing status, priority, or group does not rewrite FTS. Closing a pellet therefore leaves its existing FTS row searchable without reindexing it; only purge removes that row. Memory text may be replaced by the foreground server editor: it sends the FTS5 special delete row with the old text, updates the authoritative row, and inserts the new FTS row in the same immediate transaction. Integration tests must prove that insert, edit, purge/remove, and rebuild produce identical search results.

## Timestamp rules

All stored dates are SQLite Julian day numbers in `REAL` columns. Mutations obtain time from SQLite within the transaction:

```sql
SELECT julianday('now');
```

This gives every statement in a logical mutation one captured timestamp rather than slightly different values. JSON renders timestamps as UTC RFC 3339 strings; the storage representation is not the public API.

- `created_at` never changes.
- `updated_at` changes for user-visible field, status, or explicit ordering changes.
- Internal rebalance updates do not make every pellet appear edited.
- `completed_at` is set when entering `closed` and cleared when reopening.
- Memory `updated_at` changes when an agent-created memory is first approved or when server editing changes its text.
- Editing approved agent-created text clears `approved_at`; the changed statement requires another explicit approval. Editing human-created text captures a new approval/update instant because the web edit itself is an explicit human action and the schema requires human-authored memory to remain approved.

## Optimistic server editing

For pellet and memory edits, the web interface adds no version column, trigger, event table, or timestamp-only comparison. Group edits use their explicit shared revision contract above. A response derives an opaque token from the complete materialized authoritative row. For pellets this includes project/reference identity, title, description, nullable external ID/group, status, nullable priority, complete nullable workspace ownership, creation/update/completion timestamps, and all joined workspace values. For memories it includes memory/project identity, text, provenance, creation/update timestamps, and nullable approval timestamp.

Every edit, reorder, lifecycle action, memory text replacement, and memory approval requires that token. After all request parsing and domain validation, storage acquires the normal bounded `BEGIN IMMEDIATE` writer lock, reloads the complete row, derives its token, and compares it with the submitted value. A mismatch rolls back without capturing a timestamp or changing authoritative/derived data. The HTTP layer renders 409 from the materialized current row after storage releases the connection and preserves the user's submitted draft separately. Creation has no existing row and therefore no row token.

The token is a concurrency capability, not authentication and not persisted state. It prevents silent overwrites by concurrent CLI or web actions even when SQLite timestamp resolution would otherwise make two states appear similar.

## Allocation invariants

Pellet numbers are allocated through `projects.next_pellet_number` in the same immediate transaction as insertion:

```sql
UPDATE projects
SET next_pellet_number = next_pellet_number + 1,
    updated_at = :now
WHERE project_id = :project_id
RETURNING next_pellet_number - 1;
```

The counter never moves backward, including after purge. Consequently `foo-123` is never reused for different work.

## Task-ordering invariants

For every committed transaction:

1. Every `open` or `in_progress` pellet has a positive priority.
2. Every `closed` or `maybe_later` pellet has `NULL` priority.
3. Non-null priority is unique within a project.
4. Lower priority values sort first within the active queue.
5. Ordering ties are impossible; `number` is used only as a defensive secondary sort in repair tooling.
6. A move affects only one project and is atomic with any rebalance.
7. Closed and deferred pellets are never rebalanced.
8. There is no separate `position` column, floating-point rank, or linked-list pointer.

Use a default stride of `1024`. A new open pellet added without placement options receives `max(non-null priority) + 1024`; an empty active queue starts at `1024`. A pellet created directly in `maybe_later` receives `NULL` priority.

## Moving and rebalancing

`pl move foo-20 --before foo-10` and `--after` operate as follows:

1. Begin an immediate transaction.
2. Require both the moving and target pellets to be `open` or `in_progress`.
3. Load the active project order, excluding the moving pellet when finding its new neighbors.
4. Reject a target from another project.
5. If inserting between priorities `a` and `b`, use `a + (b-a)/2` when `b-a > 1`.
6. At the head or tail, subtract or add the stride when doing so remains positive and cannot overflow.
7. If there is no safe integer gap, rebalance the active queue, reload neighbors, and retry once.
8. Update only the moving pellet’s `updated_at` and commit.

Rebalancing is deterministic by `(priority, number)` and uses one materialized-CTE update. New priorities occupy a fresh stride-aligned band above the project’s current maximum, so they cannot collide with existing unique priorities regardless of SQLite’s row-update order:

```sql
WITH
bounds AS MATERIALIZED (
    SELECT ((MAX(priority) / :stride) + 1) * :stride AS base
    FROM pellets
    WHERE project_id = :project_id
      AND priority IS NOT NULL
),
ranked AS MATERIALIZED (
    SELECT p.rowid,
           b.base
             + (ROW_NUMBER() OVER (ORDER BY p.priority, p.number) - 1)
             * :stride AS new_priority
    FROM pellets AS p
    CROSS JOIN bounds AS b
    WHERE p.project_id = :project_id
      AND p.priority IS NOT NULL
)
UPDATE pellets AS p
SET priority = (
    SELECT r.new_priority
    FROM ranked AS r
    WHERE r.rowid = p.rowid
)
WHERE p.project_id = :project_id
  AND p.priority IS NOT NULL;
```

Before executing the statement, preflight that the fresh band fits in a signed 64-bit integer. The materialized CTE captures the old maximum and order before the update. Absolute priority values are not meaningful; only their relative order and gaps matter.

## Status invariants

Allowed transitions are:

```text
open -> in_progress -> closed
open -> closed
open -> maybe_later
in_progress -> open (release)
in_progress -> maybe_later
closed -> open (reopen)
maybe_later -> open (reopen)
```

The normative transition and ownership table is:

| Command/source | Required workspace relation | Result |
|---|---|---|
| `start` from `open` | Current workspace owns no other pellet | `in_progress`; assign current workspace; retain priority |
| `start` on `in_progress` | Same pellet is owned by current workspace | Idempotent; no timestamp or position change |
| `release` from `in_progress` | Current workspace owns pellet | `open`; clear workspace; retain priority |
| `close` from `open` | No owner exists | `closed`; clear priority/workspace; set `completed_at` |
| `close` from `in_progress` | Current workspace owns pellet | `closed`; clear priority/workspace; set `completed_at` |
| `defer` from `open` | No owner exists | `maybe_later`; clear priority/workspace |
| `defer` from `in_progress` | Current workspace owns pellet | `maybe_later`; clear priority/workspace |
| `reopen` from `closed` or `maybe_later` | No owner exists | `open`; clear `completed_at` and workspace; append to active order |

Starting an open pellet fails with `workspace_already_in_progress` when the current workspace owns a different pellet. Starting or mutating an in-progress pellet owned by another workspace fails with `pellet_in_progress_elsewhere`. `release`, `close`, and `defer` may cross that boundary only with the explicit recovery tuple `--recover-workspace WORKSPACE_ID --yes`, which must match the stored owner and is validated before the short write transaction. Supplying that tuple while closing or deferring an open pellet fails write-free with `recovery_workspace_mismatch`, because an open pellet has no stored owner; ordinary ownerless close and defer remain valid. Recovery is available after a worktree is removed, is never implicit, does not authenticate a person, and performs the same owner-clearing transition. Reopen and every non-in-progress state always have `NULL` ownership.

The partial unique workspace index permits at most one `in_progress` pellet per workspace even under concurrent commands. Different workspaces in one project may each own one. Active priority remains unique across all open and in-progress rows in the whole project.

## Listing and filtering

List pellets with exact optional filters. Actionable pellets use queue order; non-actionable pellets use recency:

```sql
SELECT p.code, t.number, t.title, t.description, t.external_id, t.group_id,
       t.status, t.priority, t.workspace_id,
       w.root_path AS workspace_root_path,
       t.created_at, t.updated_at, t.completed_at
FROM pellets AS t
JOIN projects AS p USING (project_id)
LEFT JOIN project_workspaces AS w USING (workspace_id)
WHERE t.project_id = :project_id
  AND (:status IS NULL OR t.status = :status)
  AND (:external_id IS NULL OR t.external_id = :external_id)
  AND (:group_id IS NULL OR t.group_id = :group_id)
ORDER BY
  CASE
    WHEN t.status IN ('open', 'in_progress') THEN 0
    WHEN t.status = 'maybe_later' THEN 1
    ELSE 2
  END,
  CASE WHEN t.status IN ('open', 'in_progress') THEN t.priority END,
  CASE WHEN t.status = 'maybe_later' THEN t.updated_at END DESC,
  CASE WHEN t.status = 'closed' THEN t.completed_at END DESC,
  t.number DESC;
```

Closed and `maybe_later` pellets are omitted by the default `list` command, but remain available through status filters or `--all`. A closed-only list is newest-completed first; a deferred-only list is newest-updated first.

## Selecting and starting the next pellet

`next` is read-only. The current workspace's in-progress pellet wins even if it lies outside an external-ID or group focus. It never returns another workspace's in-progress pellet. If the current workspace has no pellet, external-ID and group filters apply conjunctively to open candidates.

```sql
SELECT t.*
FROM pellets AS t
WHERE t.project_id = :project_id
  AND (
      (t.status = 'in_progress' AND t.workspace_id = :workspace_id)
      OR (
          t.status = 'open'
          AND (:external_id IS NULL OR t.external_id = :external_id)
          AND (:group_id IS NULL OR t.group_id = :group_id)
      )
  )
ORDER BY CASE t.status WHEN 'in_progress' THEN 0 ELSE 1 END,
         t.priority
LIMIT 1;
```

The JSON result identifies `resume_in_progress`, `next_open`, or `none` and includes workspace ownership for in-progress rows.

`start-next` accepts the same project, external-ID, and group focus. Inside one `BEGIN IMMEDIATE` transaction it first rechecks the current workspace owner, otherwise selects the lowest-priority matching `open` pellet and updates that exact row to `in_progress` with the current workspace. If no candidate remains it returns the successful typed empty value `selection_reason: "none", pellet: null`. Constraint or selection races retry deterministically within the documented bounded policy; they never return a stale read result or leave a partial write. This atomic command, not `next` followed by `start`, is the multi-worktree claiming primitive.

## Keyword search

The CLI escapes ordinary search text into a safe FTS query. An explicitly named advanced option may accept raw FTS5 syntax later; raw syntax is not the default.

```sql
SELECT p.code, t.number, t.title, t.description, t.external_id, t.group_id,
       t.status, t.priority,
       bm25(pellets_fts, 8.0, 2.0, 1.0) AS rank
FROM pellets_fts
JOIN pellets AS t ON t.rowid = pellets_fts.rowid
JOIN projects AS p USING (project_id)
WHERE pellets_fts MATCH :query
  AND t.project_id = :project_id
  AND (:external_id IS NULL OR t.external_id = :external_id)
  AND (:group_id IS NULL OR t.group_id = :group_id)
ORDER BY rank,
         t.priority IS NULL,
         t.priority,
         t.updated_at DESC,
         t.number
LIMIT :limit;
```

Search rank orders relevance. For equal ranks, actionable pellets sort before non-actionable pellets and follow queue priority. Non-actionable ties sort by update time, newest first. Pellet number is the final deterministic tie-break. Exact external-ID and group selection use relational predicates rather than FTS tokenization; dedicated filter indexes are deferred until measurement shows they are needed.

## Purge and deletion behavior

There is no archive state and no ordinary single-pellet delete command in v1. Closed pellets remain in the database until `purge`.

Purge requires a project and deletes:

- all closed pellets in that project; or
- only closed pellets whose `completed_at` is earlier than an optional cutoff.

It never deletes open, in-progress, or `maybe_later` pellets. It never resets `next_pellet_number`. It never deletes memories, even when their text mentions a purged pellet reference. The storage layer removes derived FTS rows in the same transaction.

`VACUUM` is not automatic because it requires additional locking and may be slow. A future maintenance command may expose it.

## Schema migrations

The executable embeds a consecutive sequence of forward migrations beginning at 1. `PRAGMA user_version` is the sole authoritative on-disk schema version, version 0 denotes an empty or uninitialized database, and the schema contains no `schema_migrations` table. Migration names may appear in diagnostics but are not persisted. Released migration files are immutable; frozen database fixtures for every released version provide forward-compatibility evidence in place of persisted migration checksums.

Opening first reads `user_version` without a persistent write. Negative versions, version 0 with persistent schema, and newer versions fail with stable typed errors. Before changing journal mode, a read-only `integrity_check` rejects corrupt or incompatible files without mutation, and a version-specific read-only schema preflight rejects a supported version stamped onto the wrong schema. An older version is re-read after bounded `BEGIN IMMEDIATE`; all missing migrations, their assertions, each consecutive `user_version` advance, `foreign_key_check`, external-content FTS verification, and a final database integrity check run on one connection in one transaction before commit. A failure rolls back both schema and version, and a concurrent migrator that waited for the lock applies nothing twice. FTS tables are disposable during migration and may be rebuilt with the FTS5 `rebuild` command after authoritative tables are copied or changed; verification uses FTS5 `integrity-check` rank 1 so derived rows are compared with authoritative content. Destructive migrations require a backup mechanism first. See [architecture.md](architecture.md#migration-strategy).

Migration 3 is the consecutive project-workspace migration. It does not modify released migration 1 or the frozen v1 fixture. It deterministically treats every legacy `projects.root_path` as the initial workspace root, derives the legacy common/Git directory as `<root>/.git`, assigns the project's legacy in-progress pellet to that workspace, and preserves project IDs/codes/counters/timestamps, pellet rowids/numbers/order/timestamps, memories including the `AUTOINCREMENT` high-water mark, application metadata including unknown keys, and all authoritative text. It drops `pellets_one_in_progress_idx`, installs the workspace-scoped index and composite foreign key, rebuilds both FTS tables, verifies their integrity, and removes every temporary table. No Git or filesystem command runs in that migration transaction; later automatic bootstrap safely reconciles a moved normal workspace identity.

Migration 4 adds only the strict direct `project_code_redirects` table, its project/code index, and the four cross-table namespace triggers. Existing projects, stable IDs, codes, counters, workspaces, pellet numbers and state, memories, metadata, and both FTS indexes are unchanged. Its assertion verifies the complete version-4 schema contract and that no canonical code equals a redirect code; failure restores the complete version-3 schema and `user_version`.


Migration 5 adds `pellet_add_requests`, a strict table keyed by
`(project_id, request_id)` with a project foreign key, a SHA-256 creation-input
fingerprint, a versioned JSON creation-result snapshot, and a Julian creation
timestamp. An index on `created_at` supports database-wide expiration. Existing
queue, memory, and FTS rows are unchanged. Receipts deliberately have no pellet
foreign key, so purge does not allow a recent retry to resurrect deleted work.

Each successful add deletes receipts with `created_at < now - 2` in the same
immediate transaction as lookup and creation. Exactly two-day-old receipts are
retained; retries do not extend their original timestamp. Expiration removes
only receipts. Identical retries return the original snapshot (with the current
canonical project code); mismatched inputs return `request_id_conflict` without
writes. Number allocation and FTS writes happen only for new requests.

Migrations 6–11, 13–16, 18, 19, 22–24, and 26 added server execution, planning,
routing, model catalog, and checkpoint review tables. Migration 28 removes them
(see below); their SQL stays embedded only so older databases can migrate
forward.

Migration 12 adds `pellets.kind` (`ordinary` by default or `review_checkpoint`)
and a positive implementation revision. Scope edits and lifecycle transitions
back to open or maybe-later increment that revision, including change-and-revert
sequences. Starting, closing, and reordering preserve it.

The strict `review_checkpoint_targets` table stores project ID, checkpoint and
target numbers, deterministic ordinal, original reference, and immutable scope
snapshots within each generation. Migration 17 adds a version-checked scope
replacement operation that archives the old materialized scope in
`review_checkpoint_scope_history` before starting a new generation. It also adds
`review_checkpoint_removals` for reversible defer/restore with saved queue
neighbors; removal never completes or purges a review. See
[checkpoint management](checkpoint-management.md) for these boundaries.
A composite FK cascades when the checkpoint itself is purged. There
is deliberately no target FK: purged targets keep their selected scope. Insert
checks
allow only ordinary targets in the same project, and the kind is immutable;
checkpoint-to-checkpoint edges and cycles cannot be constructed. These rows
are a narrow review selection, not generic dependencies or an epic graph.

`review_checkpoint_readiness` derives each selected target's live status, title
and description, and a `reason`: `ready` when closed, `target_incomplete` when
open, in progress, or deferred, and `target_missing` when purged. Purge only
removes closed pellets, so `target_missing` does not block readiness. Both queue
eligibility and the materialized checkpoint JSON use this view within the same
SQLite snapshot. Creation and relative insertion/rebalancing share
`BEGIN IMMEDIATE`; start and close recheck readiness under their writer
transactions. Reordering never broadens the target set.

The shared `NewPellet` application/storage input exposes `Kind` and
`ReviewTargets`; `CreatePellet` and `CreateWebPellet` share validation and
transactional creation. Existing web create forms may omit the optional
`review_targets` comma-separated field. Inspector and list reads expose current
checkpoint state; complete-row optimistic tokens also include that observation,
so a stale UI operation cannot ignore intervening target changes.

Migration 28 (`0028_remove_server_execution`) implements
[ADR 0006](decisions/0006-remove-server-execution.md). Inside the migration
transaction, with deferred foreign keys, it drops `execution_runs`,
`execution_run_activity`, `execution_changes`, `checkpoint_triage`,
`checkpoint_finding_assessments`, `planning_chats`, `planning_draft_creations`,
`model_catalog`, `workspace_group_assignments`, `project_group_routing`, and
`workspace_run_settings`. It rebuilds `review_checkpoint_targets` without
`purged_evidence_run_id`, recreates its kind and immutability triggers,
replaces the implementation-revision trigger with one that no longer journals
live edits, recreates `review_checkpoint_readiness` from target status, and
deletes every `settings` key other than `theme`, `navigation_visible`, and
`navigation_width`. Execution history is not recoverable after this migration,
and older executables cannot open a version-28 database.

## Presentation settings

Presentation preferences use the `settings` table (migration 20): a unique text
`key` and bounded text `value`. Supported keys are `theme`, `navigation_visible`,
and `navigation_width`. Preferences apply across projects in one database; they
contain no queue selection or credentials. Each explicit
change atomically upserts one key. First-visit browser migration inserts only
missing keys, so stale browser preferences cannot overwrite saved values.

## Portable SQLite transfer format

`pl export` writes a fresh, standalone, single-file SQLite snapshot from one
consistent read transaction of a single source project. The transfer format is
independent of the live Pellets schema:

- **Application ID**: `PRAGMA application_id = 1347179602` (`0x504C5452`, ASCII
  `PLTR`). Live Pellets databases leave `application_id = 0`.
- **Format version**: `PRAGMA user_version = 1`, matching `manifest.format_version = 1`.
- **Standalone file**: written with `PRAGMA journal_mode = DELETE`, `PRAGMA synchronous = FULL`,
  `PRAGMA foreign_keys = ON`, and `PRAGMA trusted_schema = OFF`, verified to have
  zero unused freelist pages and zero `-wal`, `-shm`, or `-journal` companion
  files, then closed and published atomically without overwriting an existing path.
- **Plaintext contents**: transfer files store raw UTF-8 text (including group
  context Markdown). They exclude memories, Git bindings, workspaces, workspace
  ownership, presentation settings, FTS indexes, request logs, prior checkpoint
  scope history, undo positions, and all unrelated projects in the source database.

Normative format-version-1 schema:

```sql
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
```

### Validation of untrusted transfer files

Transfer readers treat every input file as untrusted data:

- Reject missing paths, non-regular files, and any file accompanied by `-wal`,
  `-shm`, or `-journal` companions.
- Inspect the SQLite header and stream one private temporary snapshot copy while
  computing its SHA-256 digest: require standard SQLite 3 magic, rollback-journal
  format version (`1`, rejecting WAL mode), `application_id = 0x504C5452`
  (rejecting live Pellets databases and foreign SQLite files), and supported
  `user_version = 1`.
- Open that private snapshot through a separate read-only connection
  (`mode=ro&immutable=1`, `query_only=ON`, `trusted_schema=OFF`,
  `foreign_keys=ON`) so the returned digest and validated contents always come
  from the same immutable bytes even if the input path is replaced concurrently.
- Compare `sqlite_schema` against the exact canonical format-v1 schema before
  running integrity or table queries, rejecting triggers, views, virtual tables,
  and unexpected or altered tables and indexes.
- Run `PRAGMA integrity_check` and `PRAGMA foreign_key_check`, read only with
  fixed queries verifying SQLite storage classes (`typeof`), and enforce every
  domain invariant: canonical UUID, UTC RFC 3339 timestamps (`updated_at >= created_at`,
  `completed_at >= created_at`), disjoint canonical code and aliases, bounded
  group context and preferences, contiguous 1-based `active_rank` values,
  contiguous 0-based target ordinals, 1–1000 targets per checkpoint, surviving
  targets present as ordinary pellets, missing targets absent from `pellets`,
  and `next_pellet_number` strictly greater than every pellet and target number
  in whole-project (`all`) exports.

### Live import receipts and missing-target reservations (schema v29)

Live Pellets databases store two additional `STRICT` tables for atomic transfer
imports:

- **`transfer_import_receipts`**: keyed per destination project
  (`UNIQUE (project_id, plan_token)`), recording `export_uuid`, `file_digest`,
  `plan_token`, `copy_again`, canonical `options_json`, complete `receipt_json`,
  and `imported_at`. Triggers make committed receipts immutable and forbid
  storing a different `file_digest` under an already-committed
  `(project_id, export_uuid)`. Retrying a committed `plan_token` with matching
  file identity and options returns the original receipt without inserting
  again; importing the same `export_uuid` again into the same project requires
  an explicit `--copy-again` preview and new token.
- **`transfer_reserved_target_numbers`**: keyed by `(project_id, number)`,
  recording unused numbers reserved for imported purged review targets. Triggers
  forbid mutating reservations, forbid reserving a live pellet number or any
  number `>= projects.next_pellet_number`, and forbid inserting or updating a
  live `pellets` row to occupy a reserved number. `review_checkpoint_target_kind`
  permits inserting `review_checkpoint_targets` only for live ordinary targets
  or explicitly reserved missing target numbers in the same project, so normal
  checkpoint creation continues to require live ordinary targets while imported
  purged targets remain `target_missing` in `review_checkpoint_readiness`.
- **`review_checkpoint_removal_kind`**: continues to require an open, unowned
  checkpoint for live removals, and additionally permits inserting an imported
  removed review checkpoint (`status = 'maybe_later'`, `workspace_id IS NULL`)
  only with `previous_number IS NULL`, `next_number IS NULL`, and
  `original_priority = 9223372036854775807` so imported removed reviews start at
  `implementation_revision = 1` with no source undo positions and restore at the
  destination queue tail.
