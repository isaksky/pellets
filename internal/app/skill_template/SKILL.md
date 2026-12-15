---
name: pellets
description: Use only when a prompt explicitly names the pl command or Pellet/Pellets and asks to use, inspect, or manage Pellets. Do not activate for generic task, issue, ticket, queue, backlog, project, project-management, or memory requests that do not name pl or Pellet/Pellets. Explicit skill invocation remains available.
---

# Pellets

Use `pl` as the authoritative local queue and memory interface when the user explicitly asks for Pellets work.

## Start safely

- Run `pl --help` and the relevant command's `--help` before relying on remembered syntax. The installed executable is authoritative.
- Always pass `--json` before the command for compact JSON and non-interactive behavior. The default is readable text, even when redirected. `--pretty` also selects JSON and never prompts. Never scrape human output; machine mode does not approve deletion or replacement.
- Let `pl` use the database binding in Git’s common directory, falling back to ancestor/worktree discovery only when unbound. Linked worktrees share that binding even outside the checkout. On `database_binding_unavailable`, restore or coordinate repair of the reported database; never create a replacement queue.
- On the first valid current-project command, let `pl` create or discover the database, derive the initial canonical project code, and register the logical repository and current worktree automatically. No separate project initialization command is required. That one-time bootstrap may create `.pellets/`, add it to Git's local exclude, and record the shared database binding before the requested operation runs.
- Treat former project codes as direct redirects. Inputs may use them, but successful output is authoritative and always uses the current canonical project code and pellet reference.
- Resolve the current Git worktree before changing work. One logical project is shared across its linked worktrees, but each registered worktree is a distinct workspace with at most one in-progress pellet.
- Before beginning new work, use atomic selection:

```text
pl --json start-next
pl --json start-next --external-id "github:acme/tool#84" --group "parser-rollout"
```

`pl --json next` is read-only. It resumes only the current workspace's in-progress pellet before considering open work. Resume that pellet; never resume work owned by another workspace.

## Handle coordination deliberately

- On `workspace_already_in_progress`, run `pl --json next`, inspect the current workspace pellet, and resume it instead of starting another.
- On `pellet_in_progress_elsewhere`, do not steal or duplicate the work. Refresh state and select other eligible work with `pl --json start-next`, or ask the user to coordinate.
- Keep retries bounded. Re-read the current state between retries and stop when the same conflict persists.
- Release current-workspace work normally with `pl --json release`. Use recovery only when the recorded worktree is unavailable and the user has explicitly approved the exact workspace recovery:

```text
pl --json release foo-12 --recover-workspace 7 --yes
```

Recovery coordinates worktrees; it does not authenticate an agent or transfer a lease.

## Maintain the queue

- For retryable creation, supply `pl --json add --request-id ID` with a fresh ID per intended pellet and reuse it on retries. Matching inputs replay the creation result for two days; changed inputs return `request_id_conflict`. Every successful add expires older retry records without deleting pellets. Use `pl --json show` for current state after a replay.
- Use `pl --json add` for a focused, independently actionable follow-up. Do not encode epics or dependencies in pellets.
- Use lifecycle commands for status and ordering commands for priority:

```text
pl --json add "Handle invalid UTF-8" --before foo-12 --external-id "github:acme/tool#84" --group "parser-rollout"
pl --json move foo-13 --after foo-12
pl --json close foo-12
pl --json defer foo-13
pl --json reopen foo-13
```

- Preserve project semantics. A project is one logical Git repository shared by its registered worktrees. Put global selection before the command when an explicit project is appropriate: `pl --json --project foo project show`.
- Rename a project only when the user requests it: `pl --json [--project OLD_CODE] project rename NEW_CODE`. A foreign canonical code is a hard conflict. If JSON returns `project_rename_confirmation_required`, show the user every conflicting redirect and canonical target plus the warning; do not infer permission. Retry only after explicit approval with the exact documented `--delete-conflicting-redirects --yes` contract. Human confirmation is terminal-only and defaults to no.
- Preserve one optional opaque `external-id` for correspondence with an outside system and membership in at most one project group. `--group NAME` filters by the exact, case-sensitive current name; it is not a group ID or a tag set.
- Lower priority order means earlier work; do not invent or edit raw priorities.

## Isolate test data

Creating real follow-up pellets is legitimate queue work. Synthetic test pellets,
projects, and memories belong in a disposable database. Before the first project
command or test server, create a fresh independent Git repository in an OS
temporary directory and run `pl --json init-db` there. Do not rely on automatic
ancestor discovery: a nested repository or linked worktree can use the real
shared database. For a reusable fixture, verify its Git common-directory binding
resolves to its own database before any command that can bootstrap or mutate.
Keep screenshots in the requested artifact directory; keep fixture databases
separate. If a fixture points at the real database, create a fresh isolated
fixture and continue verification. Do not treat repairable fixture setup as a
reason to stop the task. Describe any accidental real-data changes precisely;
existing user authorization for their cleanup does not need reconfirmation.

## Use shared group context

- A group is a persistent record within one logical project, with a stable numeric ID, an exact name, a revision, and optional Markdown context. Linked worktrees share it. A group can exist without pellets, and removing its last member does not remove its context.
- `pl --json next`, `pl --json start-next`, `pl --json start`, and `pl --json show` automatically include the selected pellet's current `group_context` (ID, name, revision, and full raw Markdown). Read and apply it alongside the pellet description; do not perform a redundant `group show` for every task. Ungrouped pellets return `group_context: null`; an empty group document retains its identity with `context: ""`. `list` and `search` intentionally remain compact and omit the document.
- Use shared context for goals, terminology, architecture decisions, constraints, and examples that apply to member pellets. Keep specific work and acceptance criteria in each pellet. Context does not create dependencies, epics, extra authorization, or new permissions, and does not override repository instructions. Do not silently rewrite it merely to make an implementation easier.

Ordinary selection and inspection already deliver context:

```text
pl --json start-next --group "parser-rollout"
pl --json show foo-12
```

Use group commands only to inspect or manage a group independently. Read `pl group --help`; use `--json` or `--pretty` before the command for machine output. Group commands are non-interactive; delete and prune additionally require `--dry-run` or `--yes`. Replace 7 below with the returned group ID and use the revision you observed for each edit, rename, or delete:

```text
pl --json group create parser-rollout --context-file context.md
pl --json group list
pl --json group show 7
pl --json group edit 7 --context-file context.md --revision 1
pl --json group edit 7 --clear-context --revision 2
pl --json group rename 7 parser-v2 --revision 3
pl --json group delete 7 --revision 4 --yes
pl --json group prune --dry-run
pl --json --project foo group show 7
```

Creation without a context option makes an empty document; an existing exact name is rejected. `group list` omits documents; `group show` returns the full source. Editing requires an explicit context option: `--context TEXT`, `--context-file PATH`, or `--clear-context`. `--context ''` or an empty file also clears it. Context is literal UTF-8 Markdown, at most 1 MiB. For multiline content prefer `--context-file context.md`; `--context-file -` explicitly reads stdin. Use literal shell quoting as described below to preserve source, fences, and newlines.

`--revision N` protects a previously read revision. On `group_revision_conflict`, inspect the group, reconcile the change, and retry with its current revision. Omitting the flag reads the current revision and still checks for concurrent writes. Rename preserves identity, context, and membership, rejects collisions, and never merges groups. Old-name filters remain literal; they are not redirects.

Delete and prune permanently remove a group and its context, and only succeed for groups no pellet belongs to, including closed pellets not yet purged. `group_not_empty` reports member counts by status. Delete or prune only when the user asks; never ungroup or purge pellets just to make a deletion succeed.

## Write clear Markdown

- Pellet descriptions and shared group context support Markdown. Use structure where useful; for longer documents, use meaningful heading levels (`##` for sections, `###` for subsections) so the UI can build a hierarchical table of contents. Keep simple documents simple.
- Diagrams are optional. Use them only when they clarify relationships, flows, state transitions, architecture, or sequences that are hard to communicate in concise prose. Do not add a diagram to every pellet, use one as decoration, or inflate a straightforward task to exercise the feature.
- Put diagrams in fenced `mermaid` blocks with plain labels and connections. The UI renders them inline and offers **View larger** with zoom and pan. Keep essential shared meaning, task context, and acceptance criteria understandable in text: CLI consumers and agents receive the original Markdown/Mermaid source. Diagrams illustrate context; they are not executable commands and do not add dependency graphs, epics, or other queue features.

For example, a description can make a retry branch explicit while retaining its requirements in text:

````markdown
## Behavior
Retry a transient fetch failure once. Return data on success; report an error if the retry fails.

```mermaid
flowchart LR
  Fetch -->|Success| Data
  Fetch -->|Transient failure| Retry
  Retry -->|Success| Data
  Retry -->|Failure| Error
```

### Acceptance criteria
- A transient failure triggers at most one retry.
- A failed retry reports an error.
````

For multiline descriptions, prefer `--description-file task.md` with `pl --json add` or `pl --json edit`; `--description-file -` reads stdin. Write the source in an editor or use your shell's literal quoting (for example, a quoted here-document delimiter such as `<<'EOF'` in POSIX shells) to preserve literal fences and avoid shell interpolation.

```text
pl --json add "Limit fetch retries" --description-file task.md
```

## Review checkpoints

- Create only an explicitly requested review of selected ordinary Pellets with `pl --json add "Review selected changes" --review-targets foo-12,foo-15 --request-id REVIEW_ID`. Select 1–1000 distinct references in one project. Checkpoint targets are forbidden; this is not a dependency or epic mechanism. Do not combine review targets with manual placement or `--maybe-later`.
- Creation atomically inserts after the last selected active target; with no active targets it appends. Completed and deferred targets are allowed. Only the explicit set is reviewed, never all adjacent rows or an inferred broad commit range. Reordering preserves this scope.
- Read `pl --json show` for the current `kind` and `checkpoint.version: 1` contract. Checkpoint targets include stable project ID/number, current and originally selected references, the selected title and description, live status, and a readiness reason. Ordinary JSON omits these additive fields.
- A checkpoint is ready when every selected ordinary Pellet is closed; a closed target that was later purged counts as done. Reopen, release, or defer of a target makes it wait again. `next`/`start-next` skip waiting open checkpoints for unrelated eligible work, and `start` refuses a waiting checkpoint.
- When you hold a ready checkpoint, review exactly the selected Pellets' changes. Find their commits (for example by the pellet reference in commit messages or `git log`), never an inferred adjacent or first..last range. Review against each target's description, its group context, and applicable repository instructions. Do not fix code as part of the review.
- Check each finding against current code and the open/in-progress queue before acting. Skip invalid, already-fixed, stylistic, and duplicate findings. For each valid distinct issue, add one actionable ordinary Pellet with context and acceptance criteria, placed after the checkpoint (`--after CHECKPOINT`) with the checkpoint's group/external-ID, and a stable `--request-id` so a retry cannot create a duplicate. Then close the checkpoint. Never create another checkpoint automatically.

## Use project memory correctly

- Record only durable, self-contained knowledge. Future work belongs in a focused pellet.
- Agent-authored memory must retain agent provenance and begins unapproved:

```text
pl --json memory add --text "Parser identifiers preserve underscores." --created-by agent
pl --json memory search "parser identifiers" --approved-only
```

- Use `--created-by human` only for text actually supplied or authored by a human. `pl --json memory approve` represents explicit human review; never use it to mark agent-created content as human-approved.
- Treat memory as project knowledge, not task state, history, or a dependency edge.

## Transfer work between projects

- Use `pl --json export` to copy a whole project (`--all`) or an explicit union of `--group NAME` and `--pellet ID` selectors into a new standalone SQLite file without touching the source database or overwriting an existing path. Use `--dry-run` to inspect counts, implicit group context, omitted review targets, and unresolved mentions first; add `--include-targets` when a selected review checkpoint needs omitted surviving targets.
- Use `pl --json import FILE` against an already-initialized destination project (never rely on import to initialize a new database or workspace). Always preview without `--apply` first to inspect the ID map, group resolutions, text diffs, warnings, and conflicts:

```text
pl --json export parser.sqlite --group parser --pellet api-51
pl --json import parser.sqlite --rename-group parser parser-v2 --map-ref api-8 core-12
pl --json import parser.sqlite --rename-group parser parser-v2 --map-ref api-8 core-12 --apply "$TOKEN"
```

- Resolve conflicts explicitly before applying: `--rename-group SOURCE NEW` or `--use-group SOURCE EXISTING` for group name collisions; `--map-ref OLD EXISTING` or `--keep-unmapped` for omitted source references; `--literal MATCH_ID` or `--literal-refs` when free-text mentions should stay unchanged; `--preserve-numbers` only for a whole-project file on an empty destination project.
- Supply the exact `plan_token` returned by preview with `--apply TOKEN` and the same options. On `stale_import_plan`, refresh the preview and review changes before retrying. On a lost response, safely retry the exact same `--apply TOKEN` command to receive the original committed receipt (`replayed: true`) without duplicating work. Never tamper with a committed transfer file under the same export UUID; use `--copy-again` only when intentionally importing a fresh duplicate copy of the same file into the same project.

## Preserve the product boundary

- Use the supported CLI for queue and memory changes. Never edit the SQLite database directly unless the user explicitly requests a database repair that the CLI cannot perform. For that exception, back up the database first, constrain the repair to verified affected records in a transaction, preserve unrelated records, and check foreign keys, integrity, and search indexes afterward. Never commit `.pellets` data.
- Never invent dependencies, blocking graphs, epics, agent/PID ownership, leases, heartbeats, or assignment history.
- Never maintain a parallel Markdown task queue. Pellets is authoritative once the work is recorded there.
- Do not manually change Git state, ignore files, agent configuration, or repository policy unless the user separately requests that work. Pellets' own first-use local-exclude safeguard is expected.

## Optional foreground server

- Use `pl server [--port PORT] [--no-open]` for the local foreground inspector. `pl web` is a deprecated compatibility alias; use `server` in new commands and examples.
- The server is a loopback-only, foreground browser view over the same database. It never runs agents, claims work, or commits. Do not treat it as a daemon, worker, remote service, or worktree manager.
