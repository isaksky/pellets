# Checkpoints in the Workbench queue

Reviews are full queue rows with an independent title/editor link, native
**Review · N pellets** scope disclosure, explicit status label and the
standard actions menu. Titles retain the saved text verbatim. The default is
**Review selected changes**.

The disclosure lists every explicit selected member by title, reference and
current lifecycle status. It explains why a review is waiting and marks members
not shown by the current filters. A purged member retains its selected
title/reference, is labeled **Purged**, and has no replacement link. Scope is an
explicit set, including overlaps and noncontiguous members. Queue order and
filters never change it. There are no connecting brackets, scope lanes or layout
indentation. Optional focus/hover highlighting identifies only exact visible
members. Large scopes scroll in a keyboard-focusable panel bounded to 420px or
55vh; expanding does not duplicate, nest or move actual queue records.

Row labels are **Ready**, **Waiting for N pellets** (unfinished targets),
**Reviewing** (claimed by a workspace), **Reviewed** (closed), **Deferred** and
**Removed**. Deferred and removed reviews remain visible in **All states** and
**Maybe later**, with their distinct lifecycle labels.

The navigation count is the complete project's active queue: ordinary pellets
**and** reviews in open or in-progress state. The footer repeats that count as
**N active in project**. **Queue results** (or **Workspace results**) reports the
filtered composition as **N pellets · M reviews**, with the state filter visible
beside it. Those results can include closed/deferred records when requested;
project totals ignore display filters. All three are server-rendered in the same
refresh bundle, never inferred from the currently visible DOM.

Native disclosures, focus, ordinary review selection, bounded-panel scroll and
editor drafts survive refreshes and display changes. Successful menu removal
closes the menu, focuses Undo, and refreshes the row and counts together.

## Readiness and review work

A checkpoint is ready when every selected target is closed. A target that was
closed and later purged has reason `target_missing` and does not block
readiness. Reopening, releasing, or deferring a target makes the checkpoint wait
again. `pl next` and `pl start-next` skip waiting checkpoints for unrelated
eligible work, and `pl start` refuses a waiting checkpoint.

Pellets does not run the review. An agent claims a ready checkpoint like any
other pellet, reviews the selected targets' commits against their descriptions
and repository instructions, adds an ordinary follow-up pellet for each valid
issue, and closes the checkpoint. See
[ADR 0006](decisions/0006-remove-server-execution.md).

## Inserting a checkpoint

The browser can insert before or after an active queue record. It submits that
record's exact row version and the exact versions of every selected ordinary
target. Creation verifies project isolation, target kind, selected versions and
the insertion anchor while holding `BEGIN IMMEDIATE`, then allocates the number,
captures scope, inserts the record, and rebalances queue priorities if needed.
A changed anchor or target conflicts without creating a checkpoint. Stable add
request IDs retain the existing replay guarantees for a lost response.

Omitting placement keeps the existing automatic placement after the last active
selected target, or the queue tail when every target is inactive. The CLI keeps
its existing automatic checkpoint placement and exact-group semantics.

## Editing scope and retaining history

Only an open, unowned checkpoint can change scope. The editor shows all ordinary
project records, including closed work, regardless of current browsing filters.
Saving requires the checkpoint's exact full-row version and the current version
of every chosen target. An empty scope, a foreign project, a duplicate target,
or another checkpoint is rejected atomically.

A successful save starts a new checkpoint generation. It first stores the
superseded materialized scope in the immutable
`review_checkpoint_scope_history` table, then captures the selected current
target metadata in `review_checkpoint_targets`. Changing the scope does not
move the checkpoint or alter other checkpoints that overlap it. The dialog lists
earlier scope generations.

## Removing and restoring

Remove is a reversible defer for an open, unowned checkpoint. It records the
neighboring active identities and original priority, preserves the old scope,
then changes the status to `maybe_later`. It clears active priority and never
sets a completion time. Owned checkpoints must be released first. Closed reviews
must be deliberately reopened before removal.

The checkpoint stays inspectable and appears in deferred work. Its dialog
offers Undo removal / Restore checkpoint. Restore requires its current exact
row version, reopens it, and allocates priority before the surviving original
next neighbor, otherwise after the surviving previous neighbor. If both
neighbors have left the active queue, it uses the first remaining position at
or after its old priority, otherwise the queue tail. Restoration and any
rebalance share one writer transaction. Concurrent edits make stale Undo fail
without overwriting the edit.

A deliberate CLI `reopen` clears the removal marker and preserves the CLI's
existing queue-tail behavior. Removal is never mapped to destructive purge.

## Storage and HTTP boundaries

Migration 17 adds `review_checkpoint_scope_history` and
`review_checkpoint_removals`. Migration 28 rebuilds `review_checkpoint_targets`
without retained run evidence and recreates `review_checkpoint_readiness` from
target status alone. The optional `storage.CheckpointWriter` capability exposes versioned
scope/remove/restore operations independently of generic lifecycle operations.

The browser posts to `/projects/CODE/checkpoints/REF/scope`, `/remove`, and
`/restore`, through the shared method, origin, bounded-body, and CSRF checks.
Scope targets are explicit `REF:ROW_VERSION` values. All authoritative mutation
checks run again inside the database writer transaction; UI availability is
only presentation.

## Presentation verification

`scripts/test-web-review-rows-browser.cjs` exercises the production queue with
five adjacent overlapping reviews, noncontiguous/hidden/deferred/purged members,
large scopes, native keyboard controls, sorting, live drafts/selection/focus/scroll,
and shared lifecycle counts. It captures all five themes at 1280, 1092, 800 and
390px with the sidebar available. Run it in Chromium. The checkpoint browser
suite covers creation, readiness, scope editing, removal and restore.
The gallery reuses the production row with local-only fixture actions. The parity
suite checks the exact intentional removal of the bracket gutter and displacement
from taller review rows while continuing to compare all original controls.
