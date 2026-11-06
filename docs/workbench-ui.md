# Workbench browser interface

The production browser uses the Workbench v2 presentation in
`internal/webui/templates/` and embedded offline assets. The authoritative design
reference was `pellets-exp/iterations/workbench-v2`; production does not import or
write prototype state. Palette tokens and the presentation-only dropdown component
are adapted from that reference. Go, SQLite, and Datastar remain the application
boundaries. JavaScript holds presentation state, never ownership or queue
authority. The server never runs agents ([ADR 0006](decisions/0006-remove-server-execution.md)).

## Navigation and presentation

The status bar shows the folder containing `.pellets`, abbreviating the current
OS user’s home directory as `~` (for example, `~/src`). Paths outside home stay
absolute; display separators are `/` on every platform. The full database file
path remains available on hover. The sidebar shows one project path relative to the database root, without a
leading `./`, trailing `/.git`, or repeated project name. A checkout at the
database root says **Database folder**, rather than a bare `.`. Its hover text
contains the full repository location; nonstandard Git directory names are
retained rather than guessing a checkout from them.

The first breadcrumb selects the project. The second selects the shared Queue,
Memories, Groups, or a visible workspace. Main, selected, and active workspaces
appear in the left sidebar; **All workspaces** opens the complete registry.
A workspace queue uses `/projects/CODE/tasks?workspace=ID`; existing
`/projects/CODE/workspaces/ID` links still open that workspace queue. It narrows
the queue to the pellets that workspace has claimed, plus checkpoints it owns or
whose visible targets it owns, and shows the workspace path above the filters.
The shared Queue entry point is retained. Browsing status, group, external ID,
search, and sort never claim or release work.

Queue rows are 37 pixels high with reference, lifecycle status, title, group, and
owner. Narrow layouts prioritize reference, status, and title; full metadata stays
in the dialog. Pellet dialogs open with a formatted Markdown description; title and metadata
remain editable. Memory dialogs open directly in edit mode. Their title identifies the memory once;
provenance and approval remain beside the text, while IDs and timestamps live in
**Record details**. The empty list uses the same **New memory** entry point as
the populated list, without a second creation button. Both close on a backdrop
click or Escape. Unsaved edits retain the discard guard. A fixed dialog footer places Cancel and
the primary save action on the right. More actions on the left contains lifecycle
operations and memory approval; queue and scope controls stay beside their fields.
Those actions retain optimistic conflict checks, recovery, provenance, and
explicit human memory approval. The compact menu sizes to its actions; Claim
keeps a full-width
workspace selector, showing the current checkout as **Project root** instead of
`.`. The native disclosure retains pointer, keyboard, Escape, and outside-click
behavior through live updates.

Successful **More actions → Close pellet** (including confirmed workspace
recovery with Close pellet) dismisses the record dialog and returns to the same
queue filters, sorting and workspace context. It selects no other pellet, even
when the closed record remains visible under All states. Failed or conflicting
requests retain the inspector; unsaved edits keep their existing discard guard.
`scripts/test-web-close-browser.cjs` covers this flow, ordinary dialog dismissal,
keyboard activation, phone layout and subsequent live refresh.

The sidebar lists the main workspace, the selected workspace, and every
workspace holding an in-progress pellet. A workspace holding a pellet shows a
compact **Working** label and a filled dot; its accessible name and tooltip name
the pellet (**Working on CODE-N**). The view switcher shows the same text next to
the workspace path. Idle linked checkouts live in **All workspaces**.


Record headers reserve the Unsaved indicator's space in both clean and edited
states, keeping the title and close control in place. Memory edit conflicts retain
the submitted text in the editor, show the current saved text for comparison, and
keep the discard guard until an explicit save or discard.

Creation and Settings disclosures close on Escape or an outside click without
saving or clearing their fields. Escape returns focus to the summary; nested
selectors consume the first Escape. Closed, unsaved Settings fields retain their
original version through live refreshes. These are collapsible drafts, unlike a
record dialog's explicit discard. Checkpoint insertion asks before discarding
edited title/scope, rejects dismissal while submitting, and returns focus to its
row menu without overriding a later focus choice.

Ordinary **New pellet** focuses Title on opening. Its writing surface grows to
640px where the queue pane permits it. Its Description uses GitHub-style
**Write** and **Preview** tabs; the empty textarea placeholder mentions Markdown
without adding permanent help copy. Preview is unavailable until the description
has non-whitespace text. **Expand** gives either mode more height and **Collapse**
restores the compact height. The selected size survives dismissal and live
refreshes until a confirmed creation resets the form. Both modes keep the same
height.
External ID, Group, Model, Reasoning effort, and Status live in **More options**.
The body scrolls within the available viewport while **Create pellet** stays in
the footer. Nested selectors and More options each consume their own Escape.
Successful creation closes and resets the confirmed draft, returns focus to the
opener, and briefly highlights the exact new queue row without opening an editor.
Reduced motion uses a static temporary highlight. Search, sort, filters and
workspace selection stay intact; if they exclude the row, a notice links to the
saved pellet. Failed or unconfirmed saves retain their draft and retry ID, while
input changed during a pending save remains an unfinished draft. Checkpoint and
memory creation keep their existing result flows.

`scripts/test-web-creation-browser.cjs` covers consecutive creation, draft reset
after live updates, lost-response retry, typing during save, filtered results,
focus, nested dismissal, reduced motion, and five themes at desktop, intermediate,
phone and short-window sizes in Chromium.

The creation disclosure labels stay quiet; Create pellet and Create memory
inside their expanded forms retain the shared primary button treatment. Heading
styles must not override those submitters through their component wrappers.
Checkboxes reset text-field padding at the shared style layer. Platform-native
checkbox glyphs in settings and review scope remain intentional.

Native dialog backdrop gestures must start and end outside the dialog and use
the same cancelable boundary as Escape. Feature handlers retain ownership of
dirty guards, pending-operation locks and focus restoration. A diagram backdrop
closes only the viewer and returns to its source, preserving parent edits.

Ordinary queue background clicks open the record; links, checkbox labels, and
the entire actions menu remain independent. Row menus stay visible without
hover and retain native Space/Enter activation. Keyboard title focus highlights
the complete queue row. Review titles, scope disclosures, and actions are
separate targets; the review row is deliberately not one competing click target.
Plain disclosures highlight their padded marker-and-label area. Memory cards
are one native link including text, metadata and padding, with full-card hover
and visible keyboard focus.

The Filters control shows the selected status and opens a panel for queue filters
and sorting. It stays anchored beside search without moving the toolbar. The panel
fits the viewport above the scrolling panes and dismisses on Escape, outside
click, or keyboard focus leaving it. A nested selector consumes the first Escape.
Changes apply immediately; **Clear filters** appears only when search, status,
group, or external ID differs from the default. Its visibility updates with the
server-rendered filter summary, including live searches. Sorting alone does not
show it because clearing preserves sort order. Clear filters preserves the browsing workspace
and sort order.

### Queue reordering

Priority ascending exposes a quiet six-dot grip on each open or in-progress
pellet and review row. Drag the grip with mouse, touch, or pen, or focus it and
press Space or Enter to pick up, Up/Down to choose an insertion gap, Space or
Enter to commit, or Escape to cancel. Leaving the grip with Tab also cancels a
keyboard pickup. The insertion line and announcement name
the exact destination. A drop before a visible row places the moved record
immediately before that row in the full project queue; the final gap places it
after the last visible eligible row. Hidden records retain their order. Queue
menus use the same relative move contract. The record dialog's explicit
Before/After controls remain available independently of the display sort.

Other sorts show a quiet **Queue order** link beside the filters. Switching to
that sort retains search, status, group, and workspace context.
In narrow panes, the explanation wraps below the search and filter controls so
Search remains available.
Closed and maybe-later rows have no grip. Moving owned work retains its owner;
moving a review does not change its explicit scope or readiness. A queue move
updates the list and related counts without opening or replacing the inspector,
changing the URL, or losing drafts, selection, expansion, focus, and scroll.
The browser submits versions for both the source and destination; a stale move
is rejected and the queue refreshed. If a response is lost, reordering stays
blocked until an authoritative refresh confirms the displayed order. The
dedicated `scripts/test-web-queue-reorder-browser.cjs` suite covers these flows.

The navigation sidebar collapses using the bottom-left button and starts
expanded without a saved preference. The theme selector sits at the bottom right
and offers Gruvbox Light, Gruvbox Dark, Light, Dark, and Icy. Theme, navigation
visibility, and navigation width are database-wide SQLite settings, initialized
from existing browser preferences only when unset. Saved database values take
precedence on reload. Changes apply immediately without rebuilding dialogs;
failed saves offer Retry. Browser localStorage values are fallback presentation
values applied before first paint. Theme updates do not navigate or discard input. Minor changes darken secondary light-theme
text from the prototype to retain readable contrast.

At phone widths, navigation becomes compact horizontal rows and stays
collapsible. The status bar remains
pinned, and the breadcrumb continues to navigate when the left sidebar is hidden.

### Spacing in narrow panes

Workspace navigation and breadcrumb labels truncate within their controls; full
names remain in their native titles and navigation menus. The status bar keeps
its labels on one line. Queue titles and collapsed review titles also stay on
one line with ellipsis and expose the full title on hover and in the record
editor. Expanded review scope, headings, descriptions and group cards continue
to wrap. Ordinary queue rows remain 37px high; review rows retain a separate
status and scope disclosure, reserving actions-menu space only in their heading.

Navigation and row-action menus keep their native details and form ancestry.
Shared viewport placement bounds their surfaces and scrolling height, flips them
above their trigger when needed, and repositions on viewport or pane scroll.
This prevents pane edges from hiding controls. Filters keep their
existing top-layer layout and native-select/keyboard behavior is unchanged.

### Group details and shared context

Each group card is one native link, including its metadata and padding. Hover
and keyboard focus highlight the full card; its accessible name is the group name.

**Groups** in the project navigation and view switcher opens the project group
catalog, including groups without member pellets. **+ Add** adds an empty
group using the shared group operation; duplicate exact names are rejected.
Queue group names and **Open group details** in pellet dialogs open the same
stable `/projects/CODE/groups/ID` route. Member links open pellet details; **Filter
queue by this group** explicitly applies the group's current exact name.

Group details show the current raw Markdown context and all member pellets,
including closed and deferred members. The context and identity survive the last
member leaving. Shared context starts in **Edit**, ready to type; **Preview** shows
unsaved Markdown, and an explicitly selected mode is retained. **Edit**, **Preview**,
the outline toggle, Mermaid and the diagram
zoom/pan viewer reuse the description components below, with accessible **Shared
context** labels. The source limit is 1 MiB of UTF-8; form transport accommodates
URL-encoding expansion. Empty source is valid: delete it and **Save context** to
clear it. Context is shared with every member pellet and delivered by
`pl show`, `start`, `start-next`, and `next`.

The group title is directly editable without changing the header layout. Enter
or blur saves the name; Escape restores it. Context remains editable and its
unsaved draft survives a title save. Errors appear directly below the title. It preserves group identity,
context, and membership. Both name and context mutations
submit the stable group ID and exact positive `revision` through the shared group
operations. Responses expose `data-group-id` and `data-group-revision`; the form
retains its revision while dirty. A stale save does no write, keeps the editable
draft and its selected mode, shows current saved fields, and requires an explicit
reviewed retry. Navigation and Cancel use the existing dirty-discard guard.
Live patches preserve drafts, focus, source selection, and rendered scroll;
themes never save or replace source. Presentation receipts
use project/group identity, so renaming does not reset reading state.

`POST /projects/CODE/groups` accepts `_csrf,name`;
`POST /projects/CODE/groups/ID/context` accepts `_csrf,revision,context`;
`POST /projects/CODE/groups/ID/rename` accepts `_csrf,revision,name`.
The normal local-origin, CSRF, field validation and Datastar revision contracts
apply. Stored context is raw Markdown; local rendering uses the same safe offline
renderer and diagram limits as pellet descriptions.

Run `node scripts/test-web-groups-browser.cjs` in Chromium. Disposable fixtures cover creation, empty groups,
members and last-member changes, raw context saving/clearing, 1 MiB documents,
renaming, stale drafts, offline Markdown/Mermaid, contents, zoom, keyboard guards,
live refresh, five themes, and widths from 390 to 1280px.

### Description reading and editing

Creation, record, and group-context descriptions use the same two-mode
toolbar, with the label above adjacent mode tabs. Existing pellet descriptions
open in **View / Preview**. Choose **Edit** to work on the original Markdown
source, then **View / Preview** to inspect unsaved changes. New-pellet forms
and group context start in **Write** and offer
**Preview**. Empty Preview is disabled for new pellets; empty saved
records and group context retain their reading view. Each textarea uses a
contextual placeholder to mention Markdown only when its source is empty.
Creation alone offers **Expand / Collapse**, because its source field has a fixed
height; record and group fields grow with content. Switching modes never saves
or changes source. Use **Save changes** for a pellet or **Create pellet** for a
new record. Cancel and navigation retain the dirty-discard
guard; accepting discard removes the draft.

Headings, paragraphs, emphasis, links, nested lists, task lists, blockquotes,
inline/fenced code, tables, and horizontal rules render locally in every theme.
Code and wide tables scroll within the description. Supported code languages
use the shared offline highlighter; unknown languages stay as readable code.
Fences labeled `mermaid` render local diagrams (see below). Raw HTML displays as
text. Unsafe link schemes are disabled,
images display their alternative text without fetching resources, and links open
separately so they do not navigate away from unsaved edits.

The shared description toolbar supplies the single visible label in both modes.
The original native source label remains available to assistive technology,
including **Shared context (Markdown)** in group forms; source and form ownership
are unchanged.

The selected mode, source selection, focus, and scroll positions survive live
updates and reopening a record in the same browser tab. Native source fields and
optimistic versions still own submission. If a pellet edit conflicts, its unsaved
fields remain editable and the dialog shows both submitted and current saved
fields for comparison. Review them before saving again; nothing is retried
automatically. CLI output, JSON, search and agent context continue to use the
original Markdown, with no stored HTML or migration.

Pellet dialogs provide a document-local outline toggle in rendered mode
whenever at least one Markdown heading exists. At viewport widths of **960px or
wider**, contents opens automatically exactly when there are **two or more
headings** and the rendered description's `scrollHeight` exceeds its
`clientHeight` by **more than 1px**. The 208px rail and 16px gap widen the dialog
by 224px, retaining the document's reading width. The rail and document scroll
independently. The wide rail is unboxed, with a slim marker for the current
section; the bounded list on narrower screens retains its visible edge. Short,
single-section, and headingless descriptions have no
automatic rail; headingless descriptions also have no toggle. A user's explicit
wide-screen toggle overrides the automatic rule for that record in the current
browser tab. Below 960px, the outline starts collapsed and opens a bounded list
above the document. Choosing a section collapses that list. It never overlays
the text. The compact and wide-screen choices are independent. The toggle uses
the same left-panel glyph as the workbench status bar, sits before the mode tabs,
and exposes Show/Hide description outline with `aria-expanded` and `aria-controls`.

The outline follows rendered heading nodes in document order, nested beneath
the nearest preceding lower-level heading; skipped levels do not create empty
entries. Fenced code, Mermaid source/SVG and literal HTML contribute no headings.
Labels use rendered text, including inline formatting and decoded entities.
Anchors combine the document key with a Unicode-preserving, NFKC-normalized,
lowercase heading slug. Punctuation becomes separators, empty slugs use
`section`, and numerical suffixes resolve all collisions, including names that
already end in a number. The same document source produces the same IDs; source
and database records are never rewritten.

The outline is a labeled navigation landmark with nested lists and native links.
Click or Enter focuses the destination heading and scrolls only the description
viewport, leaving a 12px inset below its edge. The dialog chrome is outside this
viewport. Navigation preserves the workbench URL, selected pellet and surrounding
scroll positions. The current entry has `aria-current="location"`, a visible
marker and emphasis; manual scrolling and asynchronous diagram resizing update
it. Focus is visible and reduced-motion preferences disable smooth scrolling.
Saved/live edits and unsaved previews rebuild the outline, retaining the current
heading and its offset where its anchor survives. Source caret and drafts retain
the existing mode-switching behavior. The feature-owned `pl-description-reader`
disconnects its listeners and resize observer when removed and observes content
blocks as well as the reading viewport, so delayed diagram layout is tracked.

`assets/markdown.js` exports `renderMarkdown(source)`, returning a DOM fragment
from a pinned, locally bundled Marked lexer. Only explicit element/attribute
choices become DOM; raw parser HTML is never inserted. Headings expose
`data-markdown-heading` for document outlines, and fences expose `data-language`.
The license and
package integrity are in `MARKED-LICENSE.txt` and `MARKED-NOTICE.txt`.
`description.js` adds presentation around native fields and keeps bounded
presentation receipts without storing a second copy of the source. Optional
`data-description-label` and `data-description-empty` customize the shared toolbar,
preview/contents accessible labels, and empty-state copy for group context.
`data-description-edit-label="Write"` changes the source tab's caption on
authoring surfaces, `data-description-preview-requires-content` disables empty
Preview for new drafts, and `data-description-expandable` enables the creation
form's two-height control. The gallery uses `data-description-transient` so its
presentation state is never stored. The default label remains Description; the
native labeled textarea owns the source.

Run `node scripts/test-web-description-browser.cjs` (with Playwright on
`NODE_PATH`) in Chromium. It checks Markdown and
plain text, exact create/edit/save/reload/CLI source retrieval, malicious content,
offline preview, refresh/conflict recovery, source and rendered selection,
and five themes at 1280, 1092 and 390 pixels. It saves real
application screenshots; `PELLETS_DESCRIPTION_BASELINE=/path/to/old/pl` captures
the original dialog as `before-description.png` for comparison. Fixture commands
use `--pretty` so historical executables predating `--json` remain supported.
Run `node --test scripts/test-web-description-fixture.cjs` for the standalone
historical/current CLI invocation regression checks (no browser required). Also run
`node scripts/test-web-description-outline-browser.cjs` in Chromium for
hierarchy, duplicate/Unicode/punctuation anchors, every link's local scroll and
keyboard focus, delayed Mermaid layout, visibility thresholds, draft/save/live
edits, content inserted above the current section through full live refreshes,
deferred restoration from Edit, repeated refreshes and observer cleanup. It
checks all five themes at 1280, 1092, 959, 678 and 390 pixels and saves application
screenshots.

Run `node scripts/test-web-task-list-browser.cjs` in Chromium for compact,
text-aligned markers in tight, loose and nested task lists. It checks existing
records, creation previews and group context across all five themes at 1280,
1092 and 390 pixels, and unchanged Markdown through preview and creation.

### Mermaid diagrams

Use a fenced `mermaid` block in a description. Record views, unsaved creation/edit
previews and proposed-pellet previews share the renderer. Native source fields,
CLI output, storage, search and agent context retain the original Markdown.

````markdown
```mermaid
flowchart LR
  Draft --> Review
  Review --> Ready
```
````

The locally bundled Mermaid **11.17.2** supports `flowchart` / `graph`,
`sequenceDiagram` and `stateDiagram` / `stateDiagram-v2`, with plain labels,
connections, groups and `accTitle` / `accDescr` accessibility text.
Diagrams fit the description without changing aspect ratio. Click a diagram,
activate it with Enter/Space, or choose **View larger** to open a viewport-sized
native modal. The viewer copies the existing vector SVG at full quality and
starts fitted (up to 100%). **− / +**, the current zoom percentage, **Fit**, and
**100%** remain visible. Zoom is bounded to **0.1%–800%**; the low minimum lets
even the maximum supported 20,000-unit diagrams fit on narrow screens.
Scroll/trackpad gestures zoom around the pointer, touch supports pinch and drag,
and dragging pans. Pan bounds keep small diagrams centered and let every edge
of a larger diagram reach the canvas with a 24px margin. Anchored zoom is
constrained only when it reaches those bounds.

With the canvas focused, **+ / −** zoom, **arrow keys** pan (Shift takes larger
steps), **F** fits, and **0** resets to centered 100%. Resizing recalculates a
fitted view; after manual zoom/pan it preserves zoom and the center subject to
pan bounds. Gestures are contained in the canvas; browser zoom shortcuts and
gestures elsewhere retain their native behavior. **Close** or **Escape** closes
only the viewer and returns focus without scrolling the originating diagram.
The parent dialog, description scroll and unsaved source remain intact.
**Mermaid source** exposes selectable/copyable text in both surfaces, including
when rendering fails. SVG accessibility titles/descriptions are retained.

For untrusted content, configuration directives and YAML frontmatter, author
CSS/classes, HTML/entities, Markdown/math labels, links/callbacks, icons/images,
external resources and `&` connection expansion are unsupported. Unsupported or
malformed input shows a bounded local diagnostic and opens its source. Other
Markdown and diagrams continue to work. This policy is conservative: reserved
words such as `style` and `click` also cannot appear inside labels.

Work is bounded to eight rendered fences per description, 4,096 characters,
80 newline/semicolon statements, 700 lexical tokens, 60 nodes and connections
(or sequence messages), 12 groups, and four parent levels. Oversized/complex
input shows a local source fallback. One queue yields between diagrams,
coalesces pending changes and checks versions before installing output.
At most 32 diagrams wait across surfaces; excess diagrams offer **Retry diagram**
once the queue drains. This uses bounded native browser
layout, not a worker or a claim that timers interrupt synchronous JavaScript.
Disconnected content drops queued work/styles; theme changes invalidate pending
results. Unchanged Datastar refreshes retain diagrams, source disclosures and an
open viewer. Theme rerenders refresh that viewer's vector/colors while retaining
zoom. Changing or removing its exact source element closes the viewer rather
than silently retargeting another diagram. Reopening starts fitted again.

`diagrams.js` owns `pl-diagram`, created by `createDiagram(source)`. Its native
activation button and keyboard-accessible canvas emit the bubbling, cancelable
`pellets-diagram-activate` event with `{source, svg, trigger}`. Preventing default
suppresses the standard viewer. `diagram-viewer.js` owns the modal and cleans up
its resize observer, pointer state and stylesheet on closure. It remaps copied
SVG IDs, ARIA/marker references and scoped CSS without parsing source again.
The `svg` reference still belongs to the inline surface. No Mermaid click
handlers are bound.
Generated CSS is scoped and SVG is rebuilt through an allowlist with unique IDs.
Both inline and viewer IDs retain safe Mermaid suffixes so marker fill/stroke
rules keep their theme colors, including when the open viewer changes theme.
Source cannot enable HTML, scripts, resources or weaker Mermaid security.
The application's CSP remains unchanged.

The runtime, full license notices and reproducible build instructions are in
`assets/MERMAID-NOTICE.txt`, `assets/MERMAID-LICENSES.txt` and
`scripts/vendor-mermaid.mjs`. No CDN, remote fonts or Node installation is needed
to build/run the Go application. Upstream references:
[configuration](https://mermaid.js.org/config/usage.html) and
[directives](https://mermaid.js.org/config/directives.html).

The development-only `/dev/design-system` has editable Mermaid examples and
malformed, unsafe and oversized source. Run
`node scripts/test-web-mermaid-browser.cjs` and the description suite above with
Playwright on `NODE_PATH` in Chromium. The Mermaid
suite checks diagram families, local errors, limits, source alternatives, IDs,
cleanup, rapid edits, offline rendering and zero application CSP violations,
plus screenshots/contrast at 1280, 1092 and 390px in all five themes. Its
`web-diagram-viewer-contract.cjs` checks click/keyboard opening, nested Escape,
focus containment/return, anchored zoom, limits, pan bounds, fit/reset, resizing,
drafts, repeated live updates, source removal, theme changes and touch input.
`web-diagram-marker-contract.cjs` verifies computed sequence/state marker colors,
scoped styles and local marker references with repeated diagrams in all five
themes, including theme changes while each viewer stays open.
The description suite covers save/reload/CLI round trips.

## Pellet model preferences

Creation forms, review checkpoint creation, and pellet editors expose **Model**
and **Reasoning effort** text fields with the placeholder **Agent default**.
They store free-text preferences for external orchestrators; Pellets never
validates them or offers a model list. Clearing a field removes the preference.

## Review queue rows

Each review has a readable title/editor link, an explicit status label, native
**Review · N pellets** disclosure and standard actions menu. The disclosure lists
the entire exact selected set with titles, statuses, links and waiting reasons,
including filter-hidden or purged members. Large scopes scroll within the row.
Optional focus/hover highlighting identifies visible members; there are no
brackets, scope lanes or implied contiguous ranges.

Status labels are **Ready** (every target closed), **Waiting for N pellets**
(unfinished targets), **Reviewing** (claimed by a workspace, named in the help
text), **Reviewed** (closed), **Deferred**, and **Removed**. A purged target
counts as done and is listed as **Purged**. Title, description, and metadata
edits never block readiness. **Save scope** changes explicit membership and
starts a new generation; the editor retains its open state on live updates.
Target reasons in the inspector use the same readable labels. The inspector
explains that an agent claims the review, reviews the targets' commits, adds
follow-up pellets, and closes it; Pellets does not run reviews.

Navigation and footer count all project records in open or in-progress state,
including reviews. The footer labels this **N active in project**. The list heading
labels the filtered **Queue results** or workspace results and gives the explicit
**N pellets · M reviews** composition. All states includes deferred/removed
reviews; browsing filters do not change the project total or review membership.

A row action menu or context menu inserts a checkpoint before or after an active
pellet. The initial scope comes from the authoritative queue since the preceding
checkpoint, independently of the current display filter or sort. It remains
editable before submission. Insertion atomically checks the anchor and target row
versions. The selected-scope composer uses columns based on the available pane
width rather than viewport minimums. Its footer places quiet **Clear selection**
before the primary **Insert review checkpoint** action, including narrow panes. A checkpoint needs explicit scope; adjacency never defines it.

Open, unowned checkpoints can change scope or be removed. Removal defers the
checkpoint and retains a restore operation; it does not purge data or complete
the review. Deferred checkpoints remain discoverable using Maybe later and All
states. Scope changes create a new generation and keep earlier scopes in
history. See [checkpoint management](checkpoint-management.md).

## UI build compatibility

Each embedded UI build has a deterministic revision derived from its templates,
assets, and protocol version. Full pages declare that revision and load assets
under `/assets/REVISION/`; relative JavaScript imports stay within the same build.
The server never serves current asset content under an older revision path.

Datastar requests must carry the matching `Pellets-UI-Revision` header. Missing or
stale revisions receive `412 ui_revision_changed` before application reads or
mutations, with no HTML fragments. Explicitly stale revisions on other browser
requests are also rejected; ordinary non-Datastar API clients without this header
retain their existing behavior. `/ui-version` exposes the current revision, and
the invalidation stream announces it before sending updates.

A loaded browser pauses updates when the server revision changes and offers an
explicit reload. Reloading does not save restored record edits or claim pellets. Tabs loaded before this revision protocol was introduced need
one ordinary manual reload: the new server prevents their old Datastar client
from consuming incompatible markup, but cannot replace JavaScript already running
in that document.

The reload button temporarily stores at most 256 KiB of unfinished form values
in this tab's session storage and consumes that handoff once on reload. Record
versions remain the original optimistic tokens; CSRF comes from
the new page. Passwords and file inputs block the handoff until cleared and are
never included. Forms are matched to their original action and request
identity. Input whose controls no longer exist is shown for copying, rather than
submitted to another action. Drafts, caret/focus, and open disclosures are restored;
no mutation is submitted by this handoff. A pending browsing filter is applied
through its read-only queue request. Oversized drafts stay in the current page.

## Verification

`test-web-workbench-browser.cjs` runs an embedded production build in disposable
Git repositories. It covers workspace selection, conflicts, dialogs, keyboard
menus, checkpoint scope/placement, themes, narrow layouts, and input
preservation. The checkpoint browser suite covers readiness, claiming,
follow-ups, closing, restart, and reopening; `test-web-review-readiness-browser.cjs`
covers readiness across target edits and reopening (set
`PELLETS_REVIEW_UPGRADE_FROM=/path/to/older/pl` to check the schema 28 upgrade).
Go storage/application tests cover atomic claims, concurrency, project
isolation, checkpoint readiness, and checkpoint generations.
`test-web-upgrade-browser.cjs` builds two distinct embedded UIs and restarts them
on the same origin and disposable database, testing existing tabs, asset graphs,
pellet/memory/creation/filter draft reloads, stale conflicts, and focus/caret
restoration. The core and Workbench browser runners use Chromium;
filter checks cover intrinsic panel height, nested controls, and short-screen
scrolling.

The navigation sidebar edge can be dragged to resize on desktop. Arrow keys
adjust the focused divider; Shift uses larger steps, Home/End use the bounds,
and double-click resets the width. The width persists in the `navigation_width`
setting. The resize handle is hidden in the mobile layout.

### Status, error, and response feedback audit

Mutation feedback uses `request-feedback.js`, shared by `app.js` and checkpoint
Remove/Undo handlers. Missing notices are recreated after authoritative patches.
Checkpoint failures stay in the action form, retain refresh and explicit retry,
and the Undo notice wraps within narrow viewports. It sits in the
invoking form or the record dialog's fixed footer when that form has external
save controls. This keeps failed-save messages visible and operable inside the
modal's top layer. Navigation uses the compact global notice. `workbench.css`
clears the inherited bottom/left/transform constraints; a short notice no longer
stretches over most of the viewport. Pending and failed requests retain drafts
and existing explicit correction/retry rules. Originally disabled controls stay
disabled when a failed request unlocks the form.
Live invalidations arriving during another read or foreground request coalesce
into one follow-up read once requests settle, rather than waiting for the
periodic fallback. This does not replay mutations or bypass draft protection.

The audit classified the notice positioning, body-level placement, and dropped
in-flight invalidations as shared defects. Empty-state actions, settings retry,
and the UI upgrade handoff already met these feedback contracts and retain their
behavior. Failures and explicit recovery remain visible.

`test-web-checkpoint-feedback-browser.cjs` forces checkpoint Remove and Undo
failures. It checks recovery, duplicate
submission protection, keyboard focus return, and five-theme responsive notice
placement. Use `PELLETS_BROWSER_ENGINE=webkit` for WebKit and optionally
`PELLETS_BROWSER_EXECUTABLE` to select an installed browser binary.

`test-web-feedback-browser.cjs` exercises failed record saves in Chromium
across all five themes at 1280, 1092 and 390px. It checks native keyboard/touch
retry, draft/focus/selection preservation, and feedback placement. Set
`PELLETS_FEEDBACK_BASELINE=/path/to/pl` and `PELLETS_BROWSER_ARTIFACTS=/path` for
matched focused before/after images. The checkpoint, settings, empty-state and
upgrade suites retain their deeper workflow checks.
`PELLETS_FEEDBACK_CASE=refresh` isolates the held-read regression; its next
invalidation must show the newly added queue row without a reload or timer tick.

### Control placement and domain audit

The placement audit traced navigation, record/group dialogs, browsing filters,
and review summaries to their application actions. The remaining defect was a
shared location formatter's database-root edge case. Ownership and optimistic
versions are unchanged.

Record footers retain quiet Cancel and primary Save on the right, lifecycle
operations on the left, and scope/order actions beside their fields. Group links
open details; the removable Group chip filters only the visible queue. Review
counts and status remain independent of ownership and visible browsing results.
Go coverage includes POSIX, drive-root, different-drive and UNC path labels.

### Workspace list and pruning

The sidebar and view switcher show the main workspace, the selected workspace,
and workspaces holding an in-progress pellet. Idle linked checkouts are available through
**All workspaces (N)** at `/projects/CODE/workspaces`. The complete view preserves
explicit workspace selection and offers **Prune missing workspaces**, using the
same operation as `pl workspace prune`. The result reports removed registrations
and reasons for retained entries; live directory refreshes preserve that receipt.
Existing `/projects/CODE/workspaces/ID` links still select a workspace queue.
Pruning keeps workspaces holding an in-progress pellet (**Work in progress needs
attention**), preserves files, and never clears ownership.
