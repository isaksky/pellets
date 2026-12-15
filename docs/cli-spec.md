# CLI Specification

The product is Pellets; the executable is `pl`. Readable text is the default interface. Agents and scripts explicitly select `--json` for stable, non-interactive JSON v1 output. This changes the former default; existing machine consumers must add `--json` before the command.

See [project-goals.md](project-goals.md) for product intent, [data-model.md](data-model.md) for invariants, and [memory.md](memory.md) for memory behavior.

## Conventions

```text
pl [global-options] <command> [command-options] [arguments]
```

- Commands and long flags use lowercase kebab-case.
- Mutating pellet commands accept a canonical or redirected reference such as `foo-123`; successful output canonicalizes it.
- Parse a reference at its final hyphen: `foo-bar-123` means project `foo-bar`, pellet number `123`.
- Pellet numbers are canonical unsigned decimal without leading zeros.
- Bare pellet numbers are rejected because one database may contain several projects. Group and memory commands use their own stable numeric IDs within the selected project.
- Project codes are 1–12 lowercase letters, digits, or internal hyphens.
- External IDs are optional, opaque, case-sensitive strings matched exactly by filters.
- Group names are opaque, case-sensitive strings. A pellet has at most one group, and group filters are exact and project-scoped. A group has stable identity and shared Markdown context independent of its members.
- Dates accepted from the CLI use RFC 3339 or `YYYY-MM-DD`; stored dates use SQLite Julian `REAL` values.
- Results and errors are human-readable text unless `--json` or `--pretty` is set; redirection never changes the selected format.
- Unknown flags and positional arguments are errors; the parser never silently guesses.

Bare `pl` prints introductory help, common commands, and usage to stdout and exits
successfully, without database discovery. `pl help`, `pl -h`, and `pl --help`
show the same help. Use `pl help COMMAND`, `pl COMMAND -h`, or
`pl COMMAND --help` for descriptions, options, and examples. Command families
(`group`, `memory`, `project`, and `skill`) show their help when invoked without
a subcommand in human mode; `pl help FAMILY SUBCOMMAND` and
`pl FAMILY SUBCOMMAND --help` also show family help.

Human usage errors explain how to proceed with relevant usage, examples, or a
help command. Misplaced global flags explain their required position before the
command. Human errors omit internal error codes and redundant parser fields;
operational details such as paths and conflicting records remain available.
Explicit `--json` and `--pretty` preserve the stable error envelopes and exit
codes, including `missing_command` when no command is supplied. Explicit help
requests remain text in all modes.

## Global options

| Option | Meaning |
|---|---|
| `--human` | Explicit alias for the default readable text. Conflicts with `--json` and `--pretty`. |
| `--json` | Compact JSON success/error envelopes; never prompt. |
| `--pretty` | Pretty JSON successes and errors; implies JSON and never prompts. May be combined with `--json`. |
| `--project CODE` | Select a registered project explicitly where the command permits it. |
| `--help`, `-h` | Print help to stdout and exit successfully. |
| `--version` | Print executable and JSON schema versions. |

No mode adds color or terminal control codes, honoring `NO_COLOR`. Human results wrap to the terminal width without truncating content; redirected results are unwrapped. Group context records retain their Markdown line layout even on narrow terminals. Human output escapes embedded control characters other than tabs/newlines; JSON preserves the exact context string. Help/version remain text in all modes. Format flags are global and precede the command, including when requesting JSON validation errors.

## Database and project selection

After strict parsing and usage validation, commands inside Git first use the
repository binding, `pellets-database.json` in Git's shared common directory.
A binding takes precedence over nearer databases. Without one, inspect ancestor
`.pellets/pellets.db` paths from the current directory and existing registered Git
worktrees; multiple distinct databases return `database_binding_conflict`.
Outside Git, use the nearest ancestor database across repository boundaries.
There is no database-path override; `--project` selects within the resolved database.

If discovery finds no database, the first valid current-project command creates
`.pellets/pellets.db` at the current Git worktree root. It registers the repository
and workspace and publishes the binding before executing the requested operation.
First use is serialized through Git's common directory, so concurrent commands in
separate worktrees share one queue. Existing installations acquire a binding on
their first successful current-project bootstrap after upgrading. `add`,
list/search/show/next and lifecycle commands, every `memory` operation, current-project `group` operations, current
`project show`, and `server` have this capability.

Help/version, invalid invocations, `init-db`, and `skill install` do not use this
bootstrap. `init-db` explicitly creates at the current directory without replacing
a repository binding. Database-level reads and purge honor existing bindings and
discovery but do not create bindings or databases; absent databases return
`database_not_found`.

Bindings contain version-1 JSON with `version` and `path`, relative to Git's
common directory when possible. An unavailable target returns
`database_binding_unavailable` (exit 5) with `binding_path` and `database_path`;
restore the target or repair the binding after stopping Pellets commands. Invalid
bindings return `database_binding_failed` (exit 5). Neither permits fallback or
creation. Conflicting discovered databases return `database_binding_conflict`
(exit 4). Setup lock contention returns `database_binding_busy` (exit 4) after
30 seconds with `lock_path`; retry, or remove a stale lock directory only after
confirming no setup remains active.

Project codes are generated without prompting. The logical repository name is the directory containing a `.git` common directory, or a bare common-directory basename with one terminal `.git` removed. Pellets lowercases ASCII letters, preserves ASCII digits, collapses every run of other characters into one hyphen, and trims edge hyphens. A non-empty normalized name of at most 12 bytes is the first candidate. Empty or longer names, and candidates already reserved as either a canonical code or redirect, use up to three normalized prefix bytes (or `p`), `-`, and the first eight lowercase hexadecimal SHA-256 digits over `true:<relative-common-dir>` or `false:<absolute-common-dir>`, using the same slash/case normalization stored in SQLite. If that candidate is occupied, attempts rehash the identity plus a NUL byte and the increasing canonical decimal attempt. Allocation and registration share one immediate transaction. An already-known common-directory identity ignores new checkout names and always reuses its stored current canonical code.

Bootstrap writes are a one-time pre-command effect, not a change to operation semantics. Once the repository is bound and the exact project/workspace is registered, `next`, `list`, `search`, `show`, memory reads, named/database-level project reads, and every dry run retain their write-free guarantees. On first use only, a valid current-project command can create the database, update Git's local exclude, publish its shared binding, and transactionally register the project/workspace before running an otherwise read-only operation. The requested read itself still performs no queue or memory mutation.

`--project CODE` and every command input that accepts a project code resolve a canonical code or one direct redirect to the stable project row. Redirects are never followed recursively. `--project CODE` does not silently let a caller mutate an unrelated repository: for pellet mutations, the resolved stable project ID in the pellet reference must match the selected/current project. Database-level and read-only administrative commands may operate across registered projects when explicitly documented. Successful JSON and human output always emits the current canonical project code and pellet references.

## Commands

### `pl init-db`

Create `.pellets/pellets.db` beneath the current directory, without registering a project.

```text
pl init-db
```

Use this at a common parent before first use in sibling repositories or linked worktrees. Fail if the database, its WAL/SHM/journal companions, or a symlinked `.pellets` metadata directory already exists; never overwrite or remove any of them.

If the new database is inside a Git work tree, add `.pellets/` to Git’s local exclude file and fail if the database or any SQLite companion path is already tracked. Index-only entries and case-equivalent paths on case-insensitive filesystems count as tracked.

### `pl project list`

List registered logical projects and every workspace identity in the selected database. This is a database-level read command and does not require the current directory to be inside a registered project. It never registers or repairs a workspace.

### `pl project show [CODE]`

Show the current logical project, or a named project when `CODE` is supplied, including its current canonical code, direct redirects, Git common directory, registered workspace IDs, roots, Git directories, relative/absolute flags, and timestamps. Current `project show` bootstraps on first use; positional `CODE` or global `--project CODE` is a database-level read and never registers the current directory. A redirected `CODE` resolves the project but the result emits its current canonical code.

Project `list` and `show` use this data shape (timestamps omitted here only for brevity):

```json
{"code":"bar","git_common_dir":"main/.git","git_common_dir_relative":true,"workspaces":[{"id":1,"root_path":"main","root_path_relative":true,"git_dir":"main/.git","git_dir_relative":true},{"id":2,"root_path":"linked","root_path_relative":true,"git_dir":"main/.git/worktrees/linked","git_dir_relative":true}],"redirects":[{"code":"foo","created_at":"2026-08-31T12:00:00Z","updated_at":"2026-08-31T12:00:00Z"}]}
```

### `pl project rename NEW_CODE`

Change a logical project's canonical public code while preserving its former code as a direct redirect.

```text
pl [--project CODE] project rename NEW_CODE
    [--delete-conflicting-redirects --yes]
```

Without `--project`, rename selects the current logical project and may bootstrap it on first use. `--project CODE` may itself be canonical or redirected and performs a database-level selection. Renaming `foo` to `bar` keeps the stable project ID and all project-local pellet numbers, makes `bar` canonical, and adds the direct redirect `foo -> bar`. Existing `foo-N` inputs continue to resolve, while all successful results emit `bar` and `bar-N`.

Renaming to the current canonical code is an idempotent success. Renaming to a redirect already owned by the same project promotes that code without confirmation and preserves the former canonical code as a redirect. The canonical code of another project is `project_code_already_registered`, a hard conflict that is never eligible for deletion.

If `NEW_CODE` is a redirect owned by another project, JSON and every noninteractive invocation return `project_rename_confirmation_required` without reading stdin. Its details contain every conflicting `code` and `canonical_target`, the warning that deletion can break or reinterpret old pellet references, and the exact `retry_argv`. Automation may retry only with both `--delete-conflicting-redirects --yes`. Those flags must be supplied together. The rename transaction revalidates the complete displayed conflict set and deletes only those rules; a changed set returns `project_redirect_conflicts_changed` without writes.

Default human mode prompts when both stdin and stdout are terminals. It lists every conflicting rule and target, repeats the warning, and asks `Delete only these redirect rules and rename OLD_CODE to NEW_CODE? [y/N]:`. Answering no, EOF, or interruption cancels without a write. Answering yes performs the same atomic conflict revalidation and rename. A failed rename leaves project and redirect state unchanged.

### `pl group`

Manage project groups and shared Markdown independently of queue membership.
`next`, `start-next`, `start`, and `show` automatically deliver context with the
pellet; read and apply it without an extra group lookup. Use group management
when inspecting or changing a group independently. Agents must use explicit
global `--json` (or `--pretty`), never parse default human output.

```text
pl --json [--project CODE] group create NAME [--context TEXT | --context-file PATH]
pl --json [--project CODE] group list
pl --json [--project CODE] group show GROUP_ID
pl --json [--project CODE] group edit GROUP_ID
    (--context TEXT | --context-file PATH | --clear-context) [--revision N]
pl --json [--project CODE] group rename GROUP_ID NEW_NAME [--revision N]
pl --json [--project CODE] group delete GROUP_ID [--revision N] (--dry-run | --yes)
pl --json [--project CODE] group prune (--dry-run | --yes)
```

Every operation selects the current logical project unless global `--project`
selects a registered project in the discovered database. Explicit selection
also works outside Git, honors project-code redirects, and never bootstraps
another project. All linked worktrees share the same group records. Same-name
groups in different projects remain independent. IDs are stable database-local
positive canonical decimal integers, without leading zeros, and are always
validated within the selected project. Use the ID returned by create/list/show.

Shared context holds goals, terminology, architecture decisions, constraints,
and examples for member pellets. Keep specific work and acceptance criteria in
the pellet. Use headings for long Markdown documents; Mermaid fenced diagrams
are optional and must leave essential meaning available in text. This context
adds no dependencies, epics, extra authorization, or permissions.
Agents must not silently rewrite it to make an implementation easier.

`create` atomically stores a new group and its initial context at revision 1.
No context option means an empty document; a group needs no pellets. An existing
exact name returns `group_name_conflict` (exit 4) without changing it, including
groups implicitly created by pellet membership. Names are nonempty valid UTF-8,
case-sensitive, and preserved exactly. Use `--` before positional arguments for
names beginning with a dash.

`--context` accepts literal Markdown. Use `--context='- item'` for text beginning
with a dash. `--context-file PATH` reads a file relative to the working directory
(or an absolute path). `--context-file -` explicitly reads stdin to EOF. Documents
are valid UTF-8, limited to 1 MiB, and stored verbatim, including Mermaid fences,
tabs, CRLF, and trailing newlines. Invalid documents return `invalid_group_context`
(exit 2); unreadable files/stdin return `group_context_read_failed` (exit 1).
An invalid payload never creates a group or changes existing context.

`edit` replaces context only. `--context ''`, `--clear-context`, and an empty file
or stdin payload deliberately clear it. Omission returns `missing_edit` (exit 2)
without changing context; the three context options are mutually exclusive.
`--revision N` on edit/rename compares a previously read revision atomically.
Omission reads the current revision immediately before the operation and still
detects intervening writes. A stale write returns `group_revision_conflict`
(exit 4), with `group_id`, current `revision`, `expected_revision`, and
`reload_argv`. Inspect that group, reconcile your change, and retry with the
current revision; the CLI never silently overwrites after a conflict.

`rename` retains stable identity, context, and members through the shared atomic
operation. It rejects a colliding name with `group_name_conflict` and never
merges groups. Renaming to the current name succeeds without incrementing
the revision after checking it. Context saves and name changes increment the
revision. A missing or foreign-project ID returns `group_not_found` (exit 3).

`delete` permanently removes one group and its context. It only succeeds when no
pellet belongs to the group in any status, including closed pellets not yet
purged; otherwise it returns `group_not_empty` (exit 4) with `group_id`, `name`,
`member_count`, and per-status `members` counts, and changes nothing. Move or
ungroup members with `pl edit` and purge closed members first; delete never
ungroups pellets itself, so closed records and checkpoint scope stay untouched.
`--revision N` binds the deletion to a previously read revision exactly as for
edit/rename, including the `group_revision_conflict` details. `--dry-run` runs
every check, including emptiness, without deleting. The success result is
`{"dry_run": BOOL, "group": GROUP}`, where `GROUP` is the complete single-group
record as it was before deletion.

`prune` permanently removes every group in the selected project that no pellet
belongs to, in any status, together with its context. The success result is
`{"dry_run": BOOL, "count": N, "groups": [...]}`; each entry has `id`,
`project_id`, `name`, `revision`, and `context_bytes`, sorted like `list`. An
empty selection is a successful `count: 0`. Typical cleanup is
`pl purge --project CODE --closed-before DATE` followed by `pl group prune`.

Deleted group IDs are never reused. Deletion leaves checkpoint target snapshots
and request receipts, which capture names rather than identities, unchanged. A
later `pl add`/`pl edit --group NAME` using a deleted name creates a new group
with a new ID and empty context, as for any unknown name.

Only `delete` and `prune` ask for confirmation. In default human mode with
terminal stdin and stdout, and without `--dry-run` or `--yes`, they first run
every check, show what would be removed (delete previews the start of the
context), and ask `[y/N]`. Answering no, EOF, or interruption cancels without a
write. A confirmed prune deletes only if the selection still matches the
preview by ID and revision, otherwise returning `confirmation_changed` (exit 4);
a confirmed delete is bound to the previewed revision. Without a terminal, and
always in JSON modes, they require exactly one of `--dry-run` or `--yes` and
otherwise return `confirmation_required` before any discovery or write.

All other group commands run directly without choices, confirmations, or
implicit stdin reads. Human-readable output is the default, including when
redirected. Global `--json`/`--pretty` select the standard non-interactive JSON
v1 envelope; successes use stdout, errors use stderr with empty stdout. Command
names are `group create`, `group list`, `group show`, `group edit`,
`group rename`, `group delete`, and `group prune`.
Single-group results include `id`, `project_id`, `name`, `revision`, complete
`context`, `created_at`, and `updated_at`. Lists contain only `id`, `project_id`,
`name`, and `revision`, sorted by exact binary name then ID; an empty list is `[]`.

````sh
pl --json group create empty
pl --json group create design --context-file './group context.md'
# Replace 7 with the returned ID and 3 with the revision you inspected.
pl --json --project foo group show 7
pl --json --project foo group edit 7 --context-file - --revision 3 <<'MARKDOWN'
# Shared context

## Architecture

A sends input to B. Keep this relationship understandable without the diagram.

```mermaid
flowchart LR
  A --> B
```

Preserve `backticks` and $literal text.
MARKDOWN
pl --json --project foo group edit 7 --context '' --revision 4
````

Use a file for portable multiline shell input, or a quoted heredoc delimiter in
POSIX shells with its closing delimiter at column one. Never double-quote
Markdown containing backticks or `$` substitutions. `pl group --help` and
`pl group SUBCOMMAND --help` show the family syntax and examples without discovery.

### `pl add`

Add an open pellet at the end of the project’s active priority order by default.

```text
pl add TITLE [--request-id ID] [--description TEXT | --description-file PATH]
                  [--external-id ID]
                  [--group GROUP]
                  [--model MODEL] [--reasoning-effort EFFORT]
                  [--before PELLET | --after PELLET]
                  [--maybe-later]
                  [--review-targets PELLET,PELLET]
```

- `--description-file -` reads the description from stdin.
- `--before` and `--after` are mutually exclusive and require an `open` or `in_progress` pellet in the same project.
- `--maybe-later` creates the pellet in `maybe_later` with `priority: null`; otherwise it is `open`. It is mutually exclusive with `--before` and `--after`.
- New project-local numbers are monotonically allocated and never reused.

Descriptions retain their original Markdown/Mermaid source in CLI output and
agent context. Use Markdown structure where useful, with meaningful heading
levels for the browser UI's hierarchical table of contents in longer
descriptions. Diagrams are optional: use fenced `mermaid` blocks only when they
clarify relationships, flows, states, architecture, or sequences that concise
prose cannot convey easily. Keep simple descriptions simple and essential
context and acceptance criteria understandable in text. The UI renders diagrams
inline with a larger zoom/pan viewer; diagrams add no dependency graphs, epics,
or other queue features. See [supported rendering and examples](workbench-ui.md#mermaid-diagrams).

Prefer `--description-file task.md` or `--description-file -` for multiline
descriptions with `add` or `edit`. Write the source in an editor or use literal
shell quoting (such as `<<'EOF'` in POSIX shells) to preserve fences and avoid
shell interpolation.

`--request-id` is an optional non-empty, opaque, case-sensitive key scoped to the
logical project, shared across its worktrees. Within its retention window, the
same ID and normalized creation inputs return the stored creation snapshot with
no new allocation. A different title, description content, external ID, group,
initial status, or relative placement returns `request_id_conflict` (exit 4),
including `project` and `request_id` in error details. Description filenames,
flag order, workspace identity, and canonical versus redirect spelling of the
placement project's code do not change the creation intent.

Every successful add (keyed, unkeyed, or replayed) deletes request records whose
original creation timestamp is strictly earlier than the transaction's current
time minus two days (48 hours), across all projects in that database. Cleanup,
receipt lookup, number allocation, pellet/FTS insertion, and receipt insertion
are in one immediate transaction; errors roll everything back. Retries never
extend retention. Expired keys may be reused and create new pellets. Cleanup
never deletes pellets or memories and requires no scheduled job.

A receipt preserves the original creation response after subsequent edits,
lifecycle transitions, or purge. Replaying never resurrects purged work. Output
uses the current canonical project code; `show` retrieves current pellet state.

`--review-targets` creates the narrow `review_checkpoint` kind. Supply 1–1000
distinct, explicit ordinary Pellet references in one project; a single target
is valid. Empty, missing, cross-project, or checkpoint targets are rejected.
This flag cannot combine with `--before`, `--after`, or `--maybe-later`.
Target order and project-code aliases do not affect retry identity. A different
target set conflicts with the same `--request-id`.

Creation validates and snapshots the exact selected targets, then inserts the
checkpoint immediately after the last selected active target in authoritative
priority/number order, all under one writer transaction. If no selected target
is active, it appends to the active queue. Closed and deferred targets are
allowed. Unselected rows between selected targets never enter the scope.
Reordering the checkpoint or its targets does not change the selection.

Checkpoint records add `kind: "review_checkpoint"` and a `checkpoint` object
to JSON v1 on add/show/list/search/next/start-next/lifecycle responses. Ordinary
records retain their existing shape (absent kind means ordinary). The nested
contract is explicitly versioned: `checkpoint.version` is 1, `ready` is a
boolean, and `targets` is ordered by stable target number. Each target includes
`project_id`, `number`, current canonical `reference`, immutable
`selected_reference`, the target's current `title`/`description` (the selected
snapshot when the target was purged), selected nullable `external_id` and
`group`, current nullable `status`, and `reason`. Targets are explicit
selections, never a range inferred from queue positions. Purged targets retain
their selected identity and scope and report `target_missing`.

A checkpoint removed through the web UI remains a `maybe_later` record with
optional `checkpoint.removed: true`. The web Restore action restores its saved
relative queue position. CLI `reopen` also clears the removal marker while
preserving its existing queue-tail semantics. Scope edits in the web UI start
a new generation; prior scopes remain in history. See [checkpoint management](checkpoint-management.md).

Readiness requires every selected target to be closed. Closed targets report
`ready`, unfinished targets (open, in progress, or deferred) report
`target_incomplete`, and purged targets report `target_missing`. Purge removes
only closed pellets, so `target_missing` does not block readiness. Reopening or
deferring a target makes the checkpoint wait until it is closed again. Title,
description, group, or external-ID edits never block review.

Pellets does not perform the review. The agent that claims a ready checkpoint
reviews the selected targets' commits, adds an ordinary follow-up pellet for
each valid issue, and closes the checkpoint.

`next` and `start-next` skip waiting open checkpoints while preserving exact
filters and workspace ownership rules. Checkpoints use the existing four
lifecycle statuses. Direct start/close checks readiness transactionally and
returns `review_checkpoint_not_ready` (exit 4) if needed. A read or add receipt
is an observation; use `show` to refresh current readiness.

### `pl list`

List pellets in a deterministic status-appropriate order.

```text
pl list [--status STATUS] [--external-id ID] [--group GROUP]
        [--all] [--limit N]
```

By default, show `in_progress` and `open` pellets in priority order. `--all` then shows `maybe_later` newest-updated first and `closed` newest-completed first. A status-filtered non-actionable list uses the corresponding date order. `--status` and `--all` are mutually exclusive.

### `pl next`

Return work without changing it.

```text
pl next [--external-id ID] [--group GROUP]
```

Selection is deterministic:

1. Return the current workspace's `in_progress` pellet, if present.
2. Otherwise return the lowest-priority `open` pellet matching the optional exact external ID and group filters.
3. Otherwise return a successful empty result.

The current workspace's in-progress pellet wins even when it does not match `--external-id` or `--group`; another workspace's pellet is never resumed. The JSON field `selection_reason` is `resume_in_progress`, `next_open`, or `none`. After bootstrap, `next` never registers a workspace or changes operation state. On first use it may create/register Pellets metadata before performing this read-only selection. Workers that intend to begin work immediately should use atomic `start-next` rather than composing `next` and `start`.

### `pl show`

```text
pl show PELLET
```

Return the complete pellet record. A pellet reference’s project code must identify the current/selected project.

#### Current group context in detail and selection results

`show`, `start`, `next`, and `start-next` include the pellet's current shared
group document. In JSON v1, `show` and `start` add `data.group_context`;
`next` and `start-next` add `data.pellet.group_context` when a pellet is selected.
The existing nullable `group` name is preserved. The additive object is:

```json
{"group":"parser","group_context":{"id":7,"name":"parser","revision":3,"context":"# Shared context\n\nKeep identifiers intact.\n"}}
```

`id` is the stable project-scoped group's numeric identity; `name`, `revision`,
and `context` are its current values. `context` is the complete original Markdown,
without truncation or HTML rendering. An ungrouped pellet has both `group: null`
and `group_context: null`. A group with an empty document still returns the
object, with `context: ""`. No eligible work retains `selection_reason: "none"`
and `pellet: null`, without a synthetic group context.

Membership, group name, identity, revision, and Markdown are read consistently.
Context belongs to the actual selected pellet, including when current ownership
overrides the supplied exact filters. `next` remains read-only and starts
retain atomic ownership assignment. Later calls reflect context edits, renames,
and membership changes. Read and apply the automatically supplied context
without a redundant `group show`.

Default human output and `--human` show a labeled **Group context** section next
to the pellet description, distinguishing `(ungrouped)` from `(empty)`.
Automation should explicitly use `pl --json show foo-12`, `pl --json next`,
`pl --json start foo-12`, or `pl --json start-next`; `--pretty` selects indented
JSON. `list`, `search`, and other pellet mutation/lifecycle responses keep their
existing compact contract: group names remain available, but `group_context`
and full group documents are omitted.

### `pl edit`

```text
pl edit PELLET [--title TEXT]
                     [--description TEXT | --description-file PATH]
                     [--external-id ID | --clear-external-id]
                     [--group GROUP | --clear-group]
                     [--model MODEL | --clear-model]
                     [--reasoning-effort EFFORT | --clear-reasoning-effort]
```

Model and reasoning effort are optional free-text preferences for whichever
agent or orchestrator works on the pellet; Pellets stores them and never
validates them against a model list. Clearing a field means "use the agent's
default". Set and clear flags for the same field conflict. JSON pellet responses
include `model` and `reasoning_effort` when set; human detail output shows saved
choices.

At least one edit option is required. Editing status or priority through this command is forbidden; use the lifecycle and move commands.

### `pl move`

```text
pl move PELLET (--before OTHER | --after OTHER)
```

Both pellets must belong to the same project and both must be `open` or `in_progress`. The operation uses sparse integer priority and performs a transactional active-queue rebalance only when no integer gap is available. Closed and deferred pellets cannot be moved because they have no priority.

Raw numeric priority assignment is not part of v1 because relative placement is safer for agents and preserves implementation freedom over gap size.

### `pl start`

```text
pl start PELLET
```

Move an `open` pellet to `in_progress` and assign the current workspace. Repeating `start` is idempotent only when that same workspace owns that pellet. Return `workspace_already_in_progress` if the workspace owns another pellet and `pellet_in_progress_elsewhere` if another workspace owns this pellet.

### `pl start-next`

```text
pl start-next [--external-id ID] [--group GROUP]
```

In one immediate transaction, resume the current workspace's pellet or select and start the lowest-priority matching open pellet. Selection uses the same filters as `next`. Concurrent worktrees must receive distinct pellets or a stable conflict. Exhaustion is a successful typed empty result with `selection_reason: "none"` and `pellet: null`. Bounded deterministic retry never exposes a partial write.

### `pl release`

```text
pl release PELLET
pl release PELLET --recover-workspace WORKSPACE_ID [--yes]
```

The owning workspace returns its `in_progress` pellet to `open`, clearing ownership while retaining active priority. Another workspace is rejected by default. The second form is an explicit confirmed recovery for a removed or unavailable worktree; the supplied ID must match the stored owner and the response names that workspace. It is not authentication or silent stealing.

### `pl close`

```text
pl close PELLET
pl close PELLET --recover-workspace WORKSPACE_ID [--yes]
```

Move an `open` or current-workspace `in_progress` pellet to `closed`, set `completed_at`, and clear priority and workspace ownership. Repeating `close` on a closed pellet is idempotent and does not replace the original completion time. Closing another workspace's in-progress pellet requires `--recover-workspace WORKSPACE_ID` and terminal confirmation (or `--yes` for automation) with the same recovery semantics as `release`.

### `pl reopen`

```text
pl reopen PELLET
```

Move a `closed` or `maybe_later` pellet to `open`, clear `completed_at` and any workspace ownership, and append it at the end of the active priority order. Repeating it on an open pellet is idempotent. It never starts or carries a stale owner.

### `pl defer`

```text
pl defer PELLET
pl defer PELLET --recover-workspace WORKSPACE_ID [--yes]
```

Move an `open` or current-workspace `in_progress` pellet to `maybe_later` and clear priority and workspace ownership. Repeating it on a deferred pellet is idempotent. Deferring another workspace's in-progress pellet requires `--recover-workspace WORKSPACE_ID` and terminal confirmation (or `--yes` for automation). Deferred pellets are excluded from `next` and the active priority index until reopened.

### `pl search`

Search title, description, and external-ID text with FTS5.

```text
pl search QUERY [--external-id ID] [--group GROUP]
                [--status STATUS] [--limit N]
```

Search includes every status by default so closed pellets remain discoverable in FTS without participating in queue maintenance. Ordinary query text is escaped into safe FTS terms. Exact external-ID and group filtering are relational and independent of tokenization. Results sort by FTS relevance, actionable records before non-actionable records on a relevance tie, active priority, update time newest first, and finally pellet number for deterministic ties.

### `pl export`

Export one source project or an explicit subset of groups and pellets to a
standalone, versioned SQLite transfer file without modifying the source database
or overwriting an existing path.

```text
pl [--project CODE] export FILE (--all | --group NAME ... | --pellet ID ...)
    [--include-targets] [--dry-run]
```

- Project selection uses the current registered Git repository or global
  `--project CODE` (canonical code or direct redirect). Export opens the source
  database through a read-only (`mode=ro`), `query_only=ON` connection while
  preserving normal WAL visibility, never bootstraps a database or registers a
  workspace, never runs migrations or crash recovery, and rejects incompatible
  schemas or databases requiring recovery without modifying the source file or
  journal.
- An explicit selector is required:
  - `--all` exports every surviving pellet in every status, every group
    including empty groups, all source project aliases, and the project's
    `next_pellet_number` counter.
  - `--group NAME` (repeatable) exports the exact case-sensitive group, its full
    Markdown context, and all its members in every status (including empty groups).
  - `--pellet ID` (repeatable) exports one pellet and, if grouped, its group
    with full context without pulling in unselected siblings. Redirected
    spellings resolve to the canonical source identity.
- Repeat or combine `--group` and `--pellet` to take their deduplicated union.
  Combining `--all` with `--group` or `--pellet`, unknown groups or pellets,
  and foreign project references are rejected.
- Text mentions never expand the selection, and selecting an ordinary pellet
  never pulls in review checkpoints that target it.
- A selected review checkpoint requires all of its surviving targets:
  - Without `--include-targets`, normal export fails (`omitted_review_targets`,
    exit 4) with the omitted target IDs and writes no file.
  - With `--include-targets`, omitted surviving targets and their groups' full
    context are added without unselected siblings and listed in `added_targets`.
  - Already-purged targets remain recorded as missing snapshots (`target_missing = 1`)
    and do not require `--include-targets`.
- `--dry-run` inspects the selection without creating or touching `FILE`,
  reporting counts by status and kind, group names and context byte sizes,
  `added_targets`, `omitted_targets`, `unresolved_mentions` (matching canonical
  code and aliases in pellet titles/descriptions, group context, and retained
  target snapshots), `private_context` (flagging groups with context, especially
  those carried implicitly by selected pellets or added targets), and `warnings`.
- Normal export writes a fresh standalone rollback-journal SQLite snapshot (see
  [Portable SQLite transfer format](data-model.md#portable-sqlite-transfer-format))
  to a temporary file in the destination directory, verifies integrity and zero
  freelist/companion files, and publishes it atomically without overwriting an
  existing path (`export_path_exists`, exit 4).

### `pl import`

Validate a portable SQLite transfer file, preview importing its groups,
pellets, and review checkpoints into an initialized destination project, or
atomically apply a previously previewed plan.

```text
pl [--project CODE] import FILE
    [--apply TOKEN]
    [--preserve-numbers]
    [--rename-group SOURCE NEW ...]
    [--use-group SOURCE EXISTING ...]
    [--map-ref OLD EXISTING ...]
    [--literal MATCH_ID ...]
    [--literal-refs]
    [--keep-unmapped]
    [--copy-again]
```

- **Read-only preview and validation:**
  - `FILE` is staged as a private read-only snapshot, hashed with SHA-256, and
    validated against the transfer schema contract, types, bounds, foreign keys,
    and domain invariants before planning. Malformed files, live databases,
    unsupported format versions, companion files (`-wal`/`-shm`/`-journal`),
    executable schema objects, and incomplete review scopes are rejected.
  - Destination project selection uses the current registered Git repository or
    global `--project CODE` (canonical code or direct redirect). Preview opens
    the destination database strictly read-only (`mode=ro`, `query_only=ON`,
    `trusted_schema=OFF`), never bootstraps a database or registers a workspace,
    never runs migrations or hot-journal recovery, and performs zero writes.
- **Numbering:**
  - Default copy allocates consecutive numbers in ascending source number order
    starting at the destination project's `next_pellet_number`, using the
    destination's canonical code without filling gaps.
  - `--preserve-numbers` requires a whole-project (`--all`) transfer file and a
    destination project that has never allocated a pellet (`next_pellet_number = 1`)
    and has no groups. It keeps source numbers and copies the source's
    `next_pellet_number` (including purged gaps). Ineligible requests are
    rejected (`preserve_numbers_ineligible`, exit 4) without falling back to
    renumbering.
  - Explicit ID mappings are returned even when source and destination IDs are
    identical. Existing destination pellets, redirects, and text are never
    modified.
- **Group resolution options:**
  - Incoming groups create distinct destination groups at revision 1 with their
    context rewritten through the complete ID map. An exact name collision with
    an existing destination group blocks apply (`group_conflict`) until resolved:
  - `--rename-group SOURCE NEW` (repeatable) creates the incoming group under an
    unused destination name.
  - `--use-group SOURCE EXISTING` (repeatable) attaches incoming members to an
    existing destination group, keeping its context and revision, showing the
    context diff and any discarded incoming context bytes, and binding the
    existing group's revision into the apply token.
  - All group names are resolved together; unknown names, conflicting rules,
    duplicate new names, and renames targeting existing destination groups are
    rejected. Group names are never rewritten in free text.
- **Single-pass reference rewriting and resolution options:**
  - The complete ID map is built before processing text so forward references,
    cycles, self-references, and same-project copies are replaced simultaneously
    in one pass while preserving all other bytes, Markdown formatting, and line
    endings.
  - Pellet titles and descriptions, imported group contexts (excluding contexts
    discarded by `--use-group`), and retained checkpoint target snapshot titles
    and descriptions are scanned for the source canonical code and source
    aliases using exact boundary rules (longest valid code first; never matching
    tokens touching letters, digits, underscores, or hyphens).
  - Inline code spans, fenced code blocks, and Markdown link labels are
    rewritten. URLs, Markdown link destinations, and file paths are protected,
    left unchanged, and reported with owner, field, line/column, snippet, and a
    deterministic `match_id` derived from the file digest, owner, field, and
    original byte offset. External IDs, model preferences, and unrelated codes
    are left untouched. Field sizes (including the 1 MiB group context limit)
    are revalidated after substitution.
  - `--literal MATCH_ID` (repeatable) keeps one specific previewed text match
    unchanged; unknown match IDs are rejected (`unknown_match_id`, exit 3).
  - `--literal-refs` disables all free-text reference substitutions while
    keeping structured group membership and review checkpoint scope remapping.
    Mutually exclusive with `--literal` and `--map-ref`.
  - Source references outside the export selection remain unchanged and report
    whether the original spelling resolves in the destination database or will
    match a newly allocated destination ID. They block apply
    (`unmapped_source_reference`) until resolved with `--map-ref OLD EXISTING`
    (repeatable; validates `OLD` in the source project/aliases without
    overriding included pellets or creating conflicting alias rules, validates
    `EXISTING` in the selected destination project/aliases, and affects text
    only) or acknowledged with `--keep-unmapped`. Protected and literal matches
    of omitted references cannot be rewritten by `--map-ref` and require
    `--keep-unmapped` to acknowledge.
  - `--copy-again` authorizes planning and applying a fresh copy of a transfer
    file whose `export_uuid` has already been committed into the selected
    destination project, and is bound into the plan token. Without
    `--copy-again`, previewing an already-imported transfer reports an
    `already_imported` conflict (withholding `plan_token`) and applying with a
    new token fails with `import_already_applied` (exit 4).
- **Queue, lifecycle, checkpoints, missing targets, and apply token:**
  - `in_progress` pellets are imported as `open` with workspace ownership
    cleared; active pellets append to the queue tail in source `active_rank`
    order (compacting/rebalancing existing active priorities while preserving
    relative order whenever tail headroom is exhausted); `closed` and
    `maybe_later` states and portable metadata (`created_at`, `external_id`,
    `model`, `reasoning_effort`, `completed_at`) are preserved; `updated_at` is
    set to the later of source `updated_at` and import time; local
    `implementation_revision` starts at `1`.
  - Removed review checkpoints preserve removal state (`maybe_later`,
    `checkpoint.removed = true`) without prior scope history or source undo
    positions, and restore at the destination queue tail.
  - Review checkpoint scopes remap target numbers and `selected_reference`,
    rewrite snapshot titles and descriptions through the same single-pass map,
    and recompute readiness. Purged missing targets (`target_missing = 1`)
    reserve one unused number per distinct missing target in the same allocation
    pass (or keep their purged gap under `--preserve-numbers`), are listed
    separately in `reservations`, never create live pellets, and remain
    `target_missing` for readiness.
  - Preview emits the standard `--json` envelope (`mode: "preview"`) and
    readable human output with destination summary, counts, ID map,
    reservations, group resolutions, queue and lifecycle changes, review
    checkpoints, text diffs, match locations, warnings, and conflicts. Only an
    applicable plan (zero conflicts) emits a deterministic `plan_token` bound to
    the file digest, destination database and project identity, prior import
    count for that export UUID, resolved options, deterministic plan (including
    queue planning state), affected group revisions, and referenced destination
    rows, excluding wall-clock time.
- **Atomic apply (`--apply TOKEN`) and safe retries:**
  - `--apply TOKEN` requires an initialized, registered destination project and
    never bootstraps a new database or workspace. It reads one validated private
    snapshot of `FILE` (identical bytes and digest), opens a SQLite write
    transaction (`BEGIN IMMEDIATE`), and checks destination import receipts
    before writing:
    - If `export_uuid` was already committed to the destination project with a
      different SHA-256 digest, both preview and apply fail with
      `import_uuid_digest_mismatch` (exit 4).
    - If `TOKEN` matches a previously committed receipt for the same destination
      project, `export_uuid`, digest, and normalized options, apply returns the
      original committed receipt (`mode: "apply"`, `applied: true`,
      `replayed: true`) with the original ID map and reservations without
      inserting duplicate records—even if destination state changed afterward or
      two invocations raced concurrently. Reusing a committed token with
      different options or a different export fails with `import_token_mismatch`
      (exit 4).
    - Otherwise, apply rebuilds the deterministic plan under `BEGIN IMMEDIATE`
      and verifies `applicable == true` and `plan_token == TOKEN`. Any change in
      destination state, group revision, queue, referenced rows, or options
      rejects the apply with `stale_import_plan` (exit 4) and asks for a new
      preview without writing.
  - On token match, apply commits the advanced `next_pellet_number`, missing
    target reservations, new/renamed groups (revision 1), queue rebalance if
    needed, pellets, `pellets_fts` index rows, `review_checkpoint_targets`,
    `review_checkpoint_removals`, and the durable `transfer_import_receipts` row
    together in one atomic transaction. Any error rolls back the entire import
    with zero rows, FTS entries, receipts, or consumed numbers.
  - The same transfer file can seed multiple distinct destination projects
    without `--copy-again`; receipts are scoped per destination project. Separate
    exports receive fresh UUIDs and never synchronize or deduplicate work.

### `pl purge`

Permanently delete closed pellets from a project.

```text
pl purge --project CODE [--closed-before DATE] [--yes]
pl purge --project CODE [--closed-before DATE] --dry-run
```

- With no date filter, select every closed pellet in the project.
- With `--closed-before`, select only pellets completed before the cutoff.
- Never select open, in-progress, or `maybe_later` pellets.
- Terminal human mode displays the exact closed records and asks once. `--yes` is required when prompts are unavailable; JSON mode never prompts. The exact displayed set and complete record versions are revalidated under the writer lock before deletion.
- `--dry-run` returns the count and references without deleting.
- Purge does not delete memories or reuse pellet numbers.

### `pl memory`

Memory commands are specified in [memory.md](memory.md#cli-contract):

```text
pl memory add
pl memory list
pl memory show
pl memory search
pl memory approve
pl memory remove
```

### `pl skill install`

Install the embedded portable Pellets Agent Skill without discovering or opening a Pellets database.

```text
pl skill install [--scope repo|personal]
                 [--agent codex|claude|antigravity|both|all]
                 [--yes] [--dry-run] [--force]
```

| Option | Meaning |
|---|---|
| `--scope repo|personal` | Select repository or personal installation. |
| `--agent codex|claude|antigravity|both|all` | Select one agent's destination, `both` (Codex and Claude, unchanged for existing scripts), or `all` three. |
| `--yes` | Suppress only the final write confirmation. It does not choose missing values or approve replacement of differing files. |
| `--dry-run` | Return the complete plan and embedded content without any directory, temporary-file, or target write. No final confirmation is required. |
| `--force` | Permit replacement of differing regular target files. It never permits a symlink, non-regular target, unsafe parent, or path escape. |

The exact destination matrix is:

| Scope | Codex | Claude | Antigravity |
|---|---|---|---|
| Repository | `<git-root>/.agents/skills/pellets/SKILL.md` | `<git-root>/.claude/skills/pellets/SKILL.md` | `<git-root>/.agents/skills/pellets/SKILL.md` |
| Personal | `<home>/.agents/skills/pellets/SKILL.md` | `<home>/.claude/skills/pellets/SKILL.md` | `<home>/.gemini/config/skills/pellets/SKILL.md` |

Antigravity reads workspace skills from the same `.agents/skills` directory as
Codex, so a repository install for both agents shares one file. Each selected
agent still gets its own target entry with that path; the file is preflighted
and written once, and every entry sharing it reports the same result. The
personal Antigravity path is the one the Antigravity app, IDE, and CLI all read;
see the [Antigravity skill guidance](https://antigravity.google/docs/skills).

`<git-root>` is Git's resolved current worktree root, including linked-worktree semantics. `<home>` comes from the operating system's user-home API. A personal selection never substitutes a repository-relative location. Repository installation creates ordinary untracked files the user may choose to commit. The command never edits `.gitignore`, Git local exclude, the index, commits, `AGENTS.md`, `CLAUDE.md`, settings, or `.pellets` data.

Explicit `--json` and `--pretty` invocations never prompt or read stdin implicitly. They require both `--scope` and `--agent`; a write also requires `--yes`. Missing choices return `missing_skill_choices` with exit 2. A write without an available final confirmation returns `confirmation_required` with exit 6. Unknown choice values are `invalid_skill_scope` or `invalid_skill_agent`, and unavailable repository scope is `repository_scope_unavailable`; all fail before target creation.

The wizard runs by default when both stdin and stdout are interactive terminals. Supplied choices are retained and only missing choices are asked. When Git is available, the scope prompt is exactly:

```text
Git repository root: <git-root>
Choose installation scope:
  1) Repository
  2) Personal (<home>)
  0) Cancel
Scope:
```

Outside a Git worktree, Repository is omitted and Personal is selected after this explanation:

```text
Repository scope is unavailable because the current directory is not inside a Git work tree.
Using Personal scope rooted at <home>.
```

The agent prompt is:

```text
Choose agent target:
  1) Codex
  2) Claude
  3) Both (Codex and Claude)
  4) Antigravity
  5) All
  0) Cancel
Agent:
```

After read-only preflight, terminal human mode prints the selected scope, the repository root when applicable, and every exact destination. A differing regular file is labeled `(different existing file)` and an identical file `(already current)`. One approval covers all displayed installation and replacement work: `Install the Pellets skill and replace every differing existing skill file at these destinations? [y/N]:` when replacing, otherwise `Install the Pellets skill at every displayed destination? [y/N]:`. `--yes` skips installation approval but does not approve differing-file replacement; `--force` supplies replacement approval. Fully identical targets need no confirmation or write. The installer revalidates the planned paths and contents; changes during confirmation return `skill_plan_changed` without replacement.
Empty input, `0`, `cancel`, `c`, `q`, `quit`, `n`, or `no` cancels at the applicable prompt. Cancellation exits 0, writes no files, and reports `status: "cancelled"` with per-target `result: "cancelled"` for targets already planned. Invalid interactive answers are explained and retried without writing.

Normal JSON results use `command: "skill install"`:

```json
{"schema_version":1,"command":"skill install","data":{"status":"installed","scope":"repo","agent":"both","repository_root":"/work/repo","targets":[{"agent":"codex","path":"/work/repo/.agents/skills/pellets/SKILL.md","result":"installed"},{"agent":"claude","path":"/work/repo/.claude/skills/pellets/SKILL.md","result":"idempotent"}]}}
```

Overall `status` is `installed` when any target was installed or replaced and `idempotent` when every target already matched. Per-target results are `installed`, `replaced`, or `idempotent`. Dry-run uses overall `dry_run`, includes `content`, and reports `would_install`, `would_replace` when `--force` is present, `would_conflict` for an unforced differing file, or `idempotent` per target.

Before any multi-target write, every destination, existing parent, file type, permission, and content state is preflighted. A target or descendant parent symlink, non-regular target, non-directory parent, path escape, or unusable parent returns `skill_target_unsafe` with exit 4 even under `--force`. Files are replaced atomically. If a later target write fails, `skill_install_failed` reports whether rollback completed; the invocation restores replaced bytes/modes and removes only files and empty directories it created, so `both` or `all` never intentionally leaves one agent updated and another stale.

The embedded artifact contains only portable instructions and narrow `name: pellets`/`description` frontmatter. Its implicit trigger applies only when a prompt explicitly names the `pl` command or Pellet/Pellets. It explicitly rejects generic task, issue, ticket, queue, backlog, project, project-management, and memory requests that do not name `pl`/Pellets. Explicit skill invocation remains available. See the current official [OpenAI Codex skill guidance](https://developers.openai.com/codex/skills) and [Claude Code skill guidance](https://code.claude.com/docs/en/skills).

### `pl server`

Run the optional local server and inspector in the foreground.

```text
pl [--project CODE] server [--port PORT] [--no-open]
```

- Inside Git, database discovery and first-use bootstrap are identical to other current-project commands: the repository binding wins, otherwise existing worktree/ancestor databases are discovered, or a project-local database is created when none exists. Outside Git, the server opens the nearest database in the current directory or its ancestors, including an empty database, with no current project workspace. It never scans child repositories. If no database exists, `database_not_found` explains how to run inside a Git worktree or create a common-parent database with `pl init-db`. `--project` selects the initial project area when it exists; the interface can inspect every registered project in that database.
- The only listener address is IPv4 `127.0.0.1`. There is no bind-address flag. Omitted `--port` starts at 7419 and increments only when a port is already in use, stopping at the first available port or failing at 65535 without wrapping. Explicit `--port` accepts 1 through 65535 and requires that exact port; explicit canonical port `0` requests an OS-selected available port. Other listener errors stop startup immediately.
- Print `http://127.0.0.1:PORT` followed by one newline after the listener is ready. This foreground command is the sole exception to the normal JSON-success envelope.
- Unless `--no-open` is present, open the default browser only after readiness. A launcher failure writes a useful warning to stderr while leaving the printed URL and server usable.
- Remain in the foreground until interrupted. Interruption performs bounded graceful shutdown; `pl server` never installs, daemonizes, or registers a background service, and never runs agents or claims work on its own.
- `--json` and `--pretty` are rejected with `format_not_supported` because the command emits a plain listener URL. Default output and `--human` are supported.

`pl web [--port PORT] [--no-open]` remains a deprecated compatibility alias.
It has identical parsing and foreground behavior, but its `--help` output uses
the canonical `pl server` usage. New automation must invoke `pl server`.

The browser uses only embedded, offline assets: pinned Datastar 1.0.3 and its license, repository-owned JavaScript/CSS, system fonts, and standard-library HTTP/templates. There is no runtime CDN, font/icon fetch, Node/npm build, WebSocket, service worker, or remote API. A first visit follows `prefers-color-scheme`; the light/dark/system selector persists locally and applies before first paint.

Project pages expose every registered workspace and current pellet, all pellet states, all direct project redirects, and all authoritative memories. Project/status/exact-group/exact-external-ID/search filters are encoded in the URL; search uses the same escaped safe FTS semantics as `pl search`. Canonical project codes, pellet references, and memory IDs form current deep links. Requests using a direct old-code project or pellet path receive a temporary redirect to the equivalent current canonical path with the query string preserved. With one project the header is compact; with several projects a wide sidebar and narrow-screen drawer keep project data separated. Tasks use priority/status ordering and a wide inspector or narrow modal sheet. The task title column consumes available table width before truncating title or owner text, while genuinely constrained tables retain clean ellipsis, responsive column hiding, and horizontal scrolling. The task inspector description editor has a bounded viewport-responsive initial height, remains vertically resizable, and stays within the inspector's scroll region; create-task and memory editors keep their independent sizing. Each task row forwards clicks in non-interactive cells to its single native inspector link, without relying on positioned table-row overlays, so the pointer and keyboard affordances share one URL and preserve modified-link actions without adding duplicate interactive controls. Browser history, Escape, focus trapping/restoration, scroll preservation, dirty-form warnings, reduced motion, and recovery polling are presentation contracts.

Every task-table heading is a native link and sortable with a pointer or keyboard. The active heading alone carries `aria-sort`; its visible arrow and accessible action name expose the current direction, and activating it reverses that direction. Activating another heading starts ascending. `sort=reference|title|group|status|priority|external_id|updated` and `direction=asc|desc` are URL state. Missing or unknown components independently normalize to `priority` and `asc`, respectively, without failing the page. Header links retain the selected-task path and all current filters, filter submissions retain normalized sort state, and live fragment GETs use that same URL, so reload and history navigation reproduce the ordering.

Task-table comparison is deterministic. Reference compares the positive project-local task number. Title, group, and external ID compare by ASCII-folded byte order and then exact UTF-8 byte order; optional group and external-ID values place `NULL` after populated values in either direction. Status ascending is `in_progress`, `open`, `maybe_later`, then `closed`, and descending reverses it. Priority compares populated positive integers in the requested direction while keeping `NULL` last; the default empty-priority tail keeps `maybe_later` before `closed` and each group newest-updated first. Updated time compares the authoritative timestamp chronologically. Reference, title, status, and updated time cannot be empty under the data model. Task number ascending is the final tie-breaker regardless of selected direction.

The permitted mutations are pellet create/scalar edit/reorder/lifecycle, memory create/text edit, and memory approval. Purge, memory removal, project deletion, and any irreversible action are absent. Scalar and memory edits can address a selected project. The server serves the entire discovered database; its launch directory only influences discovery and the initial view. Lifecycle actions use the selected project. Starting requires an explicitly selected registered workspace in that project; closing, deferring, and reopening unowned tasks require no workspace. For any in-progress pellet, an explicit recovery form names the pellet and stored workspace, explains that it does not authenticate an agent, and requires confirmation.

Every existing-row mutation submits a complete-row optimistic token. A mismatch performs no write and patches an inspector fragment showing current authoritative data beside the preserved submitted draft. Invalid mutations patch actionable validation feedback with the submitted draft. Datastar requests receive HTTP 200 SSE containing element patches and an `_webResult` signal with the application status (409 for conflicts, 422 for validation, and 200/201 for success); ordinary HTTP requests retain their original status codes. Other errors retain their HTTP status and do not patch the UI. Requests must use the exact listener Host and same-loopback Origin, POST, URL-encoded form content, a process-random CSRF value in both strict cookie and form, and normal HTML escaping. Restrictive CSP and response headers permit only the embedded local application.

Live refresh is invalidation-only. One pinned read-only/query-only monitor connection compares `PRAGMA data_version` from that same connection at a bounded interval only while SSE clients exist. A changed value is coalesced into a small SSE event; native `EventSource` triggers authoritative Datastar list/detail GETs. Slower Datastar polling and every initial load recover missed events. SSE carries no row payload, database path, or capability and never owns a database connection. Every GET uses a separate read-only/query-only path and closes SQLite rows before response output.

## JSON contract

### Envelope

Every successful command emits exactly one JSON object:

```json
{"schema_version":1,"command":"next","data":{"selection_reason":"next_open","pellet":{"id":"foo-12","project":"foo","number":12,"title":"Add parser","description":"Implement strict command parsing.","external_id":"github:acme/tool#84","group":"parser-rollout","status":"open","priority":2048,"workspace":null,"created_at":"2026-08-28T20:00:00Z","updated_at":"2026-08-28T20:00:00Z","completed_at":null}}}
```

Rules:

- `schema_version` is an integer and changes only for breaking JSON changes.
- `command` is the canonical command name; nested commands use a space, for example `memory search`.
- `data` is always present and command-specific.
- Lists use arrays, including empty arrays; absent optional scalar values use JSON `null`.
- Pellet `priority` is an integer for `open` and `in_progress` records and JSON `null` for `closed` and `maybe_later` records.
- Pellet `workspace` is JSON `null` except for `in_progress`; there it contains the owning workspace ID, root path, Git-directory path, and relative/absolute flags.
- Timestamps are UTC RFC 3339 strings even though SQLite stores Julian values.
- Object key order is not contractual.
- No logs, progress messages, ANSI escapes, or prose appear on stdout in JSON mode.

Adding an optional field is backward-compatible within a schema version. Removing or changing the type/meaning of a field requires a new schema version. Golden tests cover every command’s success and error shape.

### Empty `next`

No available pellet is not an error:

```json
{"schema_version":1,"command":"next","data":{"selection_reason":"none","pellet":null}}
```

### Errors

With `--json`, errors emit one compact object to stderr and nothing to stdout (`--pretty` indents the same envelope):

```json
{"schema_version":1,"error":{"code":"workspace_already_in_progress","message":"workspace 7 already owns foo-9","details":{"workspace_id":7,"pellet_id":"foo-9"}}}
```

`code` and the types of documented `details` fields are stable. `message` is diagnostic text and may improve without a schema-version change.

SQLite lock contention is `database_busy` with exit code 4 and a stable string `details.operation`; this includes migration writer-lock acquisition and ordinary mutations. A malformed SQLite image is `database_corrupt`, while a non-SQLite or unsupported file format is `database_incompatible`; both use exit code 5, emit no success object, perform no recovery write, and expose only a stable operation name rather than raw SQL or SQLite diagnostics. Schema-version failures remain distinct as `schema_version_invalid`, `schema_version_unsupported`, and `schema_too_new`.

## Human-readable output

Default human output (also selected by `--human`) is intended for inspection, not scripting. It may use tables for lists and labeled fields for `show`, but must remain concise. Human formatting is not stable across releases.

Examples:

```text
foo-12  open  p=2048  Add parser
```

```text
No open pellets.
```

Never truncate titles or descriptions when stdout is not a terminal. Terminal output wraps without dropping data.

## stdin, stdout, and stderr

- stdin is read only when an explicit option names `-`, such as `--description-file -`, `pl group edit GROUP_ID --context-file -`, or `pl memory add --file -`, or by a documented default-human wizard or confirmation when both stdin and stdout are terminals.
- JSON commands never read stdin implicitly; this prevents an agent invocation from hanging.
- stdout contains the successful result, plus choices/previews/prompts only during terminal human interaction. For `pl server`, that result is the ready listener URL rather than JSON.
- stderr contains readable errors and actionable details by default, or the stable JSON error envelope in machine mode. A non-fatal `pl server` browser-launch warning is the documented exception.
- Help and version text go to stdout with exit code 0.
- Broken-pipe errors terminate quietly with a nonzero operational exit.

## Exit codes

| Code | Meaning |
|---:|---|
| 0 | Success, including an empty `next` or search. |
| 2 | CLI usage or validation error. |
| 3 | Database, project, pellet, or memory not found. |
| 4 | State conflict, uniqueness conflict, or database busy. |
| 5 | Database/schema/FTS failure. |
| 6 | Confirmation required for a destructive command. |
| 1 | Unexpected operational failure not covered above. |

Specific machine error codes disambiguate cases that share an exit code.

## Confirmation and idempotency rules

Routine add/edit/move/lifecycle commands need no approval. Consequential deletion, replacement and explicit recovery use a default-no decision. Decline, blank input, EOF (including a partial answer) or Ctrl-C while prompting cancels cleanly without mutation. Non-TTY invocations never read confirmation from stdin; they fail with a readable automation invocation. `--json` never implicitly approves an action. Changes to displayed records during confirmation fail atomically with `confirmation_changed`; project and skill plans retain their specific conflict diagnostics.

- `purge` displays and confirms the exact records in a terminal, or requires `--yes` without prompts.
- `memory remove` displays the project, memory ID, provenance and text for confirmation in a terminal, or requires `--yes`. Its displayed record version is rechecked under the deletion lock.
- Cross-workspace recovery always requires the explicitly requested `--recover-workspace WORKSPACE_ID`. Terminal mode displays the pellet, exact stored owner and paths, then asks once; noninteractive mode requires `--yes`. Ownership checks and atomic record revalidation still apply.
- Project rename deletes foreign redirect conflicts only after terminal human confirmation or an exact noninteractive retry with both `--delete-conflicting-redirects` and `--yes`; the transaction revalidates the displayed set.
- Noninteractive `skill install` writes require `--yes`; interactive cancellation is a successful write-free result. Differing skill files additionally require `--force` or one combined interactive installation/replacement confirmation.
- `init-db` and automatic bootstrap never overwrite an existing database.
- `start`, `close`, `reopen`, and `defer` are idempotent only when the pellet is already in their target status.
- Repeating `add` without `--request-id` creates another pellet. With a request ID, identical creation inputs replay the original result for two days; conflicting inputs fail. Every successful add prunes older request records without deleting pellets.

## Common workflows

### One repository, one database

```text
pl add "Implement parser" --description-file parser.md --external-id "github:acme/foo#84" --group "parser-rollout"
pl add "Add parser tests" --external-id "github:acme/foo#84" --group "parser-rollout"
pl add "Migrate existing configs" --external-id "github:acme/foo#85" --group "parser-rollout"
pl next --external-id "github:acme/foo#84" --group "parser-rollout"
pl start-next --external-id "github:acme/foo#84" --group "parser-rollout"
pl close foo-1
pl next --group "parser-rollout"
```

The example uses a file only as input to `add`; Pellets becomes the authoritative task state afterward.

### Several repositories, one database

```text
cd common-parent
pl init-db
cd service-a
pl add "First service-a pellet"
cd ../service-b
pl list
```

### Several worktrees, one logical project

```text
cd common-parent
pl init-db
cd main-work-tree
pl list
git worktree add ../review-work-tree review-branch
cd ../review-work-tree
pl start-next --group parser-rollout
```

Both worktrees use the same generated `<project-code>-N` references, one queue, and one memory store. Each resumes only its own in-progress pellet. If a worktree is later removed while it owns work, another workspace uses the explicit recovery form rather than silently taking it.

### Insert discovered work before an existing pellet

```text
pl add "Handle invalid UTF-8" --before foo-12
```

### Defer for human review

```text
pl defer foo-18
pl list --status maybe_later
pl reopen foo-18
```

### Purge old closed work

```text
pl purge --project foo --closed-before 2026-01-01 --dry-run
pl purge --project foo --closed-before 2026-01-01 --yes
```

## Deliberately absent commands

There are no `block`, `unblock`, `dependency`, `graph`, `ready`, `epic`, `tag`, `note`, `claim`, `assign`, `sync`, or vector/embedding commands. `next` is ordering-based, not graph-based; `start-next` is a worktree-scoped atomic lifecycle command, not an agent claim or lease.

`--group` is intentionally singular on pellet creation, edit, and query commands.
Groups have stable identity and shared context, but do not form tags,
hierarchies, dependencies, or epics; a pellet belongs to at most one group.
(`pl export` accepts repeatable `--group` only to select multiple groups for
transfer.)

### `workspace prune`

`pl [--project CODE] workspace prune [--dry-run]` removes registrations for
confirmed missing linked checkouts. Without `--project`, it resolves the current
registered project without bootstrapping a new workspace. `--json` uses the
standard envelope with command `workspace prune`; data contains `dry_run`,
`pruned` and `skipped` arrays. Each entry has an `id` and `path`; skipped entries
also have a stable `reason`. In a dry run, `pruned` lists candidates and no
registrations are changed. No confirmation flag is required.

Pruning retains the main workspace, Git-locked worktrees, existing paths (including dangling symlinks),
workspaces on unavailable storage, and workspaces holding an in-progress pellet
(reason `work_or_recovery_pending`). It rechecks workspace identity and
ownership transactionally. It never removes files, branches, or Git worktrees.
History retains its original workspace foreign keys and paths through an internal
pruned marker. A returning exact checkout registers again with the same ID. There is no archive/restore command.
