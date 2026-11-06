import { requestFeedback } from "./request-feedback.js";
import { positionMenus } from "./details-menu-layout.js";
import { highlightCode } from "./code-highlight.js";
import { renderMarkdown } from "./markdown.js";
import { rememberDescriptions, refreshDescriptions } from "./description.js";
import { refreshComponents } from "./components.js";
import { saveSetting } from "./settings.js";
import { syncQueueFilters } from "./filters.js";
import * as uiVersion from "./ui-version.js";
import { submitRelative } from "./queue-reorder.js";
import "./sidebar-resize.js";
// Presentation state is ephemeral and never supplies queue authority.
const root = document.documentElement;
const drafts = new Map(),
  scrolls = new Map(),
  expansions = new Map();
let focusReceipt = null,
  restoredReviewFocus = null,
  pendingRestore = false;
const themes = ["gruvbox-light", "gruvbox-dark", "light", "dark", "icy"];
function applyTheme(choice) {
  if (choice === "system")
    choice = matchMedia("(prefers-color-scheme: dark)").matches
      ? "dark"
      : "light";
  if (!themes.includes(choice)) choice = "gruvbox-light";
  root.dataset.themeChoice = choice;
  root.dataset.theme = choice;
  refreshComponents();
  const select = document.getElementById("theme-select");
  if (select) {
    select.value = choice;
    refreshComponents();
  }
}
function panels() {
  const hidden = root.classList.contains("navigation-collapsed"),
    el = document.getElementById("project-drawer"),
    button = document.getElementById("toggle-navigation");
  if (el) {
    el.hidden = hidden;
    el.inert = hidden;
  }
  if (button) {
    button.setAttribute("aria-expanded", String(!hidden));
    button.setAttribute("aria-label", (hidden ? "Show " : "Hide ") + "navigation");
  }
}
function formKey(form) {
  // Ordinary creation is one persistent draft surface. Its retry key is added
  // on submit; changing that key must not leave an older draft to resurrect.
  const req = form.matches("[data-pellet-create]") ? "" : form.querySelector('[name="request_id"]')?.value || "";
  return form.getAttribute("action") + "|" + req + "|" + (form.id || "");
}
function remember() {
  rememberDescriptions();
  document
    .querySelectorAll(
      "#main .create-popover form",
    )
    .forEach((form) => {
      if (form.dataset.dirty !== "true") return;
      const fields = [];
      form
        .querySelectorAll(
          'input:not([type="hidden"]),textarea,select,input[type="hidden"][name="version"]',
        )
        .forEach((el) => {
          // Rendered task markers belong to the Markdown source, not the draft.
          if (el.type === "password" || el.closest(".markdown-body")) return;
          fields.push({ name: el.name, value: el.value, checked: el.checked });
        });
      drafts.set(formKey(form), fields);
      while (drafts.size > 64) drafts.delete(drafts.keys().next().value);
    });
  document
    .querySelectorAll("#main,.review-content")
    .forEach((el) => {
      scrolls.set(scrollKey(el), {
        top: el.scrollTop,
        left: el.scrollLeft,
        following: el.scrollHeight - el.clientHeight - el.scrollTop < 32,
      });
    });
  while (scrolls.size > 96) scrolls.delete(scrolls.keys().next().value);
  document
    .querySelectorAll("#main details[id],#inspector-host [data-checkpoint-scope-editor][id]")
    .forEach((el) => expansions.set(el.id, el.open));
  const active = document.activeElement;
  const trigger = active?.matches(".select-trigger") ? active : null;
  const field = trigger
    ? document.getElementById(trigger.dataset.selectId)
    : active;
  if (
    field?.matches("input,textarea,select") &&
    field.form &&
    field.closest("#main .create-popover")
  ) {
    focusReceipt = {
      key: formKey(field.form),
      name: field.name,
      value: field.type === "checkbox" ? field.value : null,
      trigger: !!trigger,
      start: field.selectionStart,
      end: field.selectionEnd,
      direction: field.selectionDirection,
    };
  } else if (active?.closest(".checkpoint-row") && active.id) {
    focusReceipt = {id: active.id};
  } else focusReceipt = null;
}
function scrollKey(el) {
  const shell = document.querySelector(".app-shell");
  return (el.id || el.className) + ":" + shell?.dataset.project;
}
function restore() {
  const forms = Array.from(
    document.querySelectorAll(
      "#main .create-popover form",
    ),
  );
  for (const form of forms) {
    const fields = drafts.get(formKey(form));
    if (!fields) continue;
    form.dataset.dirty = "true";
    for (const el of form.querySelectorAll(
      'input:not([type="hidden"]),textarea,select,input[type="hidden"][name="version"]',
    )) {
      if (el.closest(".markdown-body")) continue;
      const field = fields.find(
        (x) =>
          x.name === el.name &&
          (el.type !== "checkbox" || x.value === el.value),
      );
      if (!field) continue;
      if (el.type === "checkbox") el.checked = field.checked;
      else el.value = field.value;
    }
  }
  document
    .querySelectorAll("#main details[id],#inspector-host [data-checkpoint-scope-editor][id]")
    .forEach((el) => {
      if (expansions.has(el.id)) el.open = expansions.get(el.id);
    });
  document.querySelectorAll("#main,.review-content").forEach(el => {
    const saved = scrolls.get(scrollKey(el));
    if (saved) { el.scrollTop = saved.top; el.scrollLeft = saved.left; }
  });
  // Recreate/synchronize custom controls after values and disclosures are
  // restored. Focus is independent of draft state: a clean control can be
  // keyboard-focused when an authoritative update arrives.
  refreshComponents();
  refreshDescriptions();
  if (focusReceipt?.id) {
    const target = document.getElementById(focusReceipt.id);
    if (target?.getClientRects().length) target.focus({preventScroll: true});
  } else if (focusReceipt) {
    const form = forms.find(
      (candidate) => formKey(candidate) === focusReceipt.key,
    );
    const field =
      form &&
      Array.from(form.elements).find((el) => el.name === focusReceipt.name && (focusReceipt.value === null || el.value === focusReceipt.value));
    const target =
      focusReceipt.trigger && field
        ? document.getElementById(field.id + "-trigger")
        : field;
    if (target && !target.disabled && target.getClientRects().length) {
      target.focus({ preventScroll: true });
      if (!focusReceipt.trigger) {
        try {
          target.setSelectionRange(
            focusReceipt.start,
            focusReceipt.end,
            focusReceipt.direction,
          );
        } catch {}
      }
    }
  }
  focusReceipt = null;
}

function saved(form) {
  if (!form?.matches) return;
  drafts.delete(formKey(form));
  if (form.matches("[data-pellet-create]"))
    form.querySelectorAll("details[id]").forEach(details => expansions.delete(details.id));
  if (form.matches("[data-insert-form]"))
    document.getElementById("insert-dialog")?.close();
}
function syncDialog() {
  const dialog = document.getElementById("record-dialog"),
    host = document.getElementById("inspector-host");
  if (!dialog || !host) return;
  const content = host.querySelector(
    "[data-inspector],.error-state,.conflict-state",
  );
  if (content && !dialog.open) {
    dialog.showModal();
    const scope = content.querySelector("[data-checkpoint-scope-editor][data-open-scope]");
    if (scope) {
      scope.open = true;
      scope.querySelector("summary")?.focus();
      return;
    }
    content
      .querySelector(
        '.record-edit input:not([type="hidden"]),.record-edit textarea',
      )
      ?.focus({ preventScroll: true });
  } else if (!content && dialog.open) dialog.close();

}
function closeRecord() {
  const close = document.querySelector(
    '#inspector-host [aria-label="Close inspector"]',
  );
  if (close) close.click();
  else {
    document.getElementById("record-dialog")?.close();
    document.getElementById("inspector-host").replaceChildren();
  }
}
function beforePatch() {
  if (!pendingRestore) {
    remember();
    pendingRestore = true;
  }
}
function afterPatch() {
  if (pendingRestore) {
    restore();
    pendingRestore = false;
  }
  initialize();
}
function initialize() {
  refreshDescriptions();
  applyTheme(root.dataset.themeChoice);
  panels();
  syncDialog();
  syncQueueFilters();
  positionMenus();
  if (restoredReviewFocus) {
    // Keep focus on the restored row once its authoritative patch arrives.
    // A filtered-out row leaves focus on Search; never steal a later user focus.
    if (document.activeElement !== document.getElementById("search")) restoredReviewFocus = null;
    else {
      const target = document.getElementById(restoredReviewFocus);
      if (target) { target.focus({preventScroll: true}); restoredReviewFocus = null; }
    }
  }
}

window.Workbench = {
  applyTheme,
  initialize,
  beforePatch,
  afterPatch,
  syncDialog,
  saved,
};
// A backdrop click must begin and end outside the dialog. Selecting text or
// dragging a control out of a dialog must not dismiss an unfinished edit.
let backdropPress = null;
function onDialogBackdrop(event) {
  const dialog = event.target;
  if (!(dialog instanceof HTMLDialogElement) || !dialog.open) return false;
  if (dialog.closest("pl-dialog")) return false; // Preview component owns its requests.
  const bounds = dialog.getBoundingClientRect();
  return (
    event.clientX < bounds.left ||
    event.clientX > bounds.right ||
    event.clientY < bounds.top ||
    event.clientY > bounds.bottom
  );
}
function requestDialogClose(dialog) {
  if (dialog.dispatchEvent(new Event("cancel", {cancelable: true}))) dialog.close();
}
document.addEventListener("pointerdown", (event) => {
  backdropPress =
    event.button === 0 && onDialogBackdrop(event) ? event.target : null;
});
document.addEventListener("pointercancel", () => {
  backdropPress = null;
});
document.addEventListener("click", (event) => {
  const dismiss = backdropPress === event.target && onDialogBackdrop(event);
  backdropPress = null;
  if (dismiss) {
    // Use the same cancelable boundary as native Escape. Feature handlers own
    // dirty guards, pending operations and nested-viewer cleanup.
    requestDialogClose(event.target);
    event.stopPropagation();
  }
}, true);
const dismissibleDetails = ".switcher,.row-menu,.record-actions,.create-popover,.project-record";
function closeDetails(details, restoreFocus = false) {
  const focused = details.contains(document.activeElement);
  details.open = false;
  if (restoreFocus || focused) details.querySelector("summary")?.focus({preventScroll: true});
}
document.addEventListener("click", (event) => {
  const toggle = event.target.closest("[data-toggle-panel]");
  if (toggle) {
    const key = toggle.dataset.togglePanel;
    root.classList.toggle(key + "-collapsed");
    saveSetting(key + "_visible", String(!root.classList.contains(key + "-collapsed")));
    try {
      localStorage.setItem(
        "pellets-panels",
        JSON.stringify({navigation: !root.classList.contains("navigation-collapsed")}),
      );
    } catch {}
    panels();
  }
  if (event.target.closest("[data-dialog-close]")) closeRecord();
  const insert = event.target.closest("[data-insert-checkpoint]");
  if (insert)
    insertCheckpoint(
      insert.closest(".task-row,.checkpoint-row"),
      insert.dataset.insertCheckpoint,
    );
  const move = event.target.closest("[data-move-row]");
  if (move) moveRow(move.closest(".task-row,.checkpoint-row"), move.dataset.moveRow);
  document
    .querySelectorAll(dismissibleDetails)
    .forEach((el) => {
      if (el.open && !el.contains(event.target)) closeDetails(el);
    });
});
document.addEventListener(
  "cancel",
  (event) => {
    if (event.target.id === "record-dialog") {
      event.preventDefault();
      closeRecord();
    } else if (event.target.id === "insert-dialog") {
      const form = event.target.querySelector("form");
      if (form?.getAttribute("aria-busy") === "true" ||
          (form?.dataset.dirty === "true" && !confirm("Discard unsaved checkpoint changes?")))
        event.preventDefault();
    }
  },
  true,
);
// Native details menus add roving keyboard navigation and type-ahead.
let typed = "",
  typedAt = 0;
document.addEventListener(
  "keydown",
  (event) => {
    let menu = event.target.closest(dismissibleDetails);
    // Safari may leave focus outside a disclosure after pointer activation.
    // Escape still dismisses that overlay, but never one behind a modal.
    if (!menu && event.key === "Escape" && !document.querySelector("dialog[open]"))
      menu = Array.from(document.querySelectorAll(dismissibleDetails)).findLast(el => el.open);
    if (!menu) return;
    const options = event.target.closest(".pellet-create-options[open]");
    if (event.key === "Escape" && options) {
      event.preventDefault();
      event.stopImmediatePropagation();
      closeDetails(options, true);
      return;
    }
    if (event.key === "Escape" && menu.open) {
      event.preventDefault();
      event.stopImmediatePropagation();
      closeDetails(menu, true);
      return;
    }
    // Editing disclosures use native field navigation, not menu type-ahead.
    if (menu.matches(".create-popover,.project-record")) return;
    if (
      !["ArrowDown", "ArrowUp", "Home", "End"].includes(event.key) &&
      !(event.key.length === 1 && !event.ctrlKey && !event.metaKey)
    )
      return;
    // Preserve native Space/Enter activation for summaries and menu actions.
    if (event.defaultPrevented || event.ctrlKey || event.metaKey || event.altKey ||
        event.key === " " || event.target.matches("input,textarea,select")) return;
    const choices = Array.from(
      menu.querySelectorAll("[role=menuitem]"),
    ).filter((x) => !x.matches(':disabled, [aria-disabled="true"]') && !x.closest("[hidden]"));
    if (!choices.length) return;
    event.preventDefault();
    menu.open = true;
    let index = choices.indexOf(document.activeElement);
    if (event.key === "Home") index = 0;
    else if (event.key === "End") index = choices.length - 1;
    else if (event.key === "ArrowDown") index = (index + 1) % choices.length;
    else if (event.key === "ArrowUp")
      index = (index - 1 + choices.length) % choices.length;
    else {
      if (Date.now() - typedAt > 700) typed = "";
      typedAt = Date.now();
      typed += event.key.toLowerCase();
      const match = choices.findIndex((x) =>
        x.textContent.trim().toLowerCase().startsWith(typed),
      );
      if (match >= 0) index = match;
    }
    choices[Math.max(0, index)].focus();
  },
  true,
);
document.addEventListener("keydown", (event) => {
  if (event.key === "ContextMenu" || (event.shiftKey && event.key === "F10")) {
    const row = event.target.closest(".task-row,.checkpoint-row");
    if (row) {
      event.preventDefault();
      const menu = row.querySelector(".row-menu");
      menu.open = true;
      menu.querySelector("button")?.focus();
    }
  }
});
document.addEventListener("contextmenu", (event) => {
  const row = event.target.closest(".task-row,.checkpoint-row");
  if (!row) return;
  event.preventDefault();
  const menu = row.querySelector(".row-menu");
  menu.open = true;
  menu.querySelector("button")?.focus();
});
function input(name, value) {
  const el = document.createElement("input");
  el.type = "hidden";
  el.name = name;
  el.value = value ?? "";
  return el;
}
function insertCheckpoint(row, direction) {
  const dialog = document.getElementById("insert-dialog"),
    source = document.querySelector("[data-checkpoint-form]");
  if (!row || !source || !row.dataset.checkpointPriority) return;
  row.querySelector(".row-menu").open = false;
  const form = document.createElement("form");
  form.id = "insert-checkpoint-form";
  form.className = "insert-form dirty-track";
  form.action = source.action;
  form.method = "post";
  form.setAttribute("data-on:submit", "@submit()");
  form.dataset.insertForm = "";
  const header = document.createElement("header"),
    title = document.createElement("h2"),
    close = document.createElement("button");
  title.textContent = "Insert checkpoint";
  close.type = "button";
  close.textContent = "×";
  close.setAttribute("aria-label", "Cancel insertion");
  close.onclick = () => requestDialogClose(dialog);
  header.append(title, close);
  const body = document.createElement("div");
  body.className = "dialog-body";
  form.append(header, body);
  const where = document.createElement("p");
  where.textContent =
    "Insert " +
    direction +
    " " +
    row.dataset.rowId +
    ". Review scope is explicit and does not follow later reordering.";
  body.append(where);
  for (const [name, value] of Object.entries({
    _csrf: source.querySelector('[name="_csrf"]').value,
    request_id: crypto.randomUUID(),
    status: "open",
    description: "",
    external_id: "",
    group: "",
    review_targets: "",
    review_target_versions: "",
    placement_target: row.dataset.rowId,
    placement_direction: direction,
    placement_target_version: row.dataset.rowVersion,
  }))
    form.append(input(name, value));
  const label = document.createElement("label");
  label.textContent = "Checkpoint title";
  const name = document.createElement("input");
  name.name = "title";
  name.value = "Review selected changes";
  name.required = true;
  label.append(name);
  body.append(label);
  const options = document.createElement("div");
  options.className = "scope-options";
  options.append(
    document.getElementById("scope-candidates").content.cloneNode(true),
  );
  const rows = Array.from(
      document.getElementById("scope-order").content.children,
    ),
    index = rows.findIndex((x) => x.dataset.rowId === row.dataset.rowId);
  let start = index;
  while (start > 0 && rows[start - 1].dataset.kind === "ordinary") start--;
  const selected = new Set(
    rows
      .slice(start, index + (direction === "after" ? 1 : 0))
      .filter((x) => x.dataset.kind === "ordinary")
      .map((x) => x.dataset.rowId),
  );
  options.querySelectorAll("input").forEach((el) => {
    el.checked = selected.has(el.value);
  });
  body.append(options);
  const footer = document.createElement("footer"),
    actions = document.createElement("div"),
    cancel = document.createElement("button");
  footer.className = "dialog-footer";
  actions.className = "dialog-footer-actions";
  cancel.type = "button";
  cancel.className = "dialog-cancel";
  cancel.textContent = "Cancel";
  cancel.onclick = () => requestDialogClose(dialog);
  const submit = document.createElement("button");
  submit.type = "submit";
  submit.className = "primary-button";
  submit.textContent = "Insert review checkpoint";
  actions.append(cancel, submit);
  footer.append(actions);
  form.append(footer);
  const sync = () => {
    const checked = Array.from(options.querySelectorAll("input:checked"));
    form.elements.review_targets.value = checked.map((x) => x.value).join(",");
    form.elements.review_target_versions.value = checked
      .map((x) => x.value + ":" + x.dataset.version)
      .join(",");
    submit.disabled = !checked.length;
  };
  options.addEventListener("change", sync);
  sync();
  dialog.replaceChildren(form);
  const opener = row.querySelector(".row-menu > summary");
  const previousFocus = document.activeElement;
  dialog.onclose = () => {
    const focused = document.activeElement;
    if (opener.isConnected && (focused === document.body || focused === previousFocus || dialog.contains(focused)))
      opener.focus({preventScroll: true});
  };
  dialog.showModal();
  name.focus();
}
function moveRow(row, direction) {
  submitRelative(row, direction);
}
function highlight(row, enabled) {
  if (!row) return;
  const refs = new Set((row.dataset.scope || "").split(" "));
  document
    .querySelectorAll(".queue-rows>.task-row")
    .forEach((el) =>
      el.classList.toggle(
        "scope-highlight",
        enabled && refs.has(el.dataset.rowId),
      ),
    );

}
for (const [type, enabled] of [
  ["mouseover", true],
  ["mouseout", false],
  ["focusin", true],
  ["focusout", false],
])
  document.addEventListener(type, (e) => {
    const row = e.target.closest(".checkpoint-row");
    if (row && !row.contains(e.relatedTarget)) highlight(row, enabled);
  });

function element(tag, className, text) {
  const el = document.createElement(tag);
  if (className) el.className = className;
  if (text !== undefined) el.textContent = text;
  return el;
}

// Inline removal is a reversible domain mutation with a versioned Undo receipt.
// It keeps browsing in place and does not manufacture a completed review.
document.addEventListener(
  "submit",
  async (event) => {
    const form = event.target;
    // A completed row action must not leave its menu blocking related patches.
    const menu = form.closest?.(".row-menu");
    if (menu && !form.matches("[data-checkpoint-remove-inline]")) menu.open = false;
    if (
      !form.matches?.("[data-checkpoint-remove-inline],[data-checkpoint-undo]")
    )
      return;
    event.preventDefault();
    event.stopImmediatePropagation();
    if (uiVersion.isOutdated()) return;
    if (form.dataset.pending) return;
    form.dataset.pending = "true";
    const button = form.querySelector("button");
    const submittedWithFocus = form.contains(document.activeElement);
    button.disabled = true;
    requestFeedback(form).hidden = true;
    uiVersion.beginRequest();
    try {
      const response = await fetch(form.action, {
        method: "POST",
        credentials: "same-origin",
        headers: uiVersion.headers({
          "Content-Type": "application/x-www-form-urlencoded",
        }),
        body: new URLSearchParams(new FormData(form)),
      });
      if (!uiVersion.inspectResponse(response)) return;
      if (!response.ok)
        throw Error(
          "Checkpoint changed; refresh its details before trying again.",
        );
      const content = new DOMParser().parseFromString(
        await response.text(),
        "text/html",
      );
      if (form.matches("[data-checkpoint-undo]")) {
        const returnFocus = submittedWithFocus && (document.activeElement === document.body || form.contains(document.activeElement));
        document.getElementById("checkpoint-undo")?.remove();
        if (returnFocus) {
          restoredReviewFocus = form.dataset.restoreFocus || null;
          document.getElementById("search")?.focus({preventScroll: true});
        }
      } else {
        const restore = content.querySelector("form[data-checkpoint-restore]");
        if (!restore)
          throw Error("Removal recorded; find Restore under Maybe later.");
        document.getElementById("checkpoint-undo")?.remove();
        const toast = element("div", "undo-toast");
        toast.id = "checkpoint-undo";
        toast.setAttribute("role", "status");
        toast.append(element("span", "", "Checkpoint removed"));
        const undo = document.createElement("form");
        undo.action = restore.getAttribute("action");
        undo.method = "post";
        undo.dataset.checkpointUndo = "";
        undo.dataset.restoreFocus = "review-actions-" + form.closest("[data-row-id]").dataset.rowId;
        for (const el of restore.querySelectorAll("input[type=hidden]"))
          undo.append(input(el.name, el.value));
        const restoreButton = element("button", "", "Undo");
        restoreButton.type = "submit";
        undo.append(restoreButton);
        toast.append(undo);
        const dismiss = element("button", "", "×");
        dismiss.type = "button";
        dismiss.setAttribute("aria-label", "Dismiss Undo");
        dismiss.onclick = () => toast.remove();
        toast.append(dismiss);
        document.body.append(toast);
        const menu = form.closest(".row-menu");
        if (menu) menu.open = false;
        restoreButton.focus({preventScroll: true});
      }
      document.dispatchEvent(new CustomEvent("pellets-refresh"));
    } catch (error) {
      const feedback = requestFeedback(form);
      feedback.hidden = false;
      feedback.textContent = error.message === "Failed to fetch" || error instanceof TypeError
        ? "Checkpoint action could not be confirmed. Refresh its details before trying again."
        : error.message;
      feedback.classList.add("request-failed");
      positionMenus();
      document.dispatchEvent(new CustomEvent("pellets-refresh"));
    } finally {
      uiVersion.endRequest();
      button.disabled = uiVersion.isOutdated();
      delete form.dataset.pending;
    }
  },
  true,
);

// Title saves update only identity/revisions, never replace the context draft.
function clearTitleDirty(form) {
  delete form.dataset.dirty;
  const inspector = form.closest('[data-inspector]');
  if (!inspector.querySelector('form[data-dirty="true"]')) inspector.classList.remove('is-dirty');
}
document.addEventListener('keydown', event => {
  const field = event.target.closest?.('.group-title-input');
  if (!field || event.isComposing) return;
  if (event.key === 'Escape') {
    event.preventDefault(); event.stopImmediatePropagation();
    if (field.form.dataset.pending) return;
    field.value = field.defaultValue;
    field.form.querySelector('[role=alert]').hidden = true;
    clearTitleDirty(field.form);
    field.blur();
  } else if (event.key === 'Enter') {
    event.preventDefault(); field.form.requestSubmit();
  }
}, true);
document.addEventListener('focusout', event => {
  const field = event.target.closest?.('.group-title-input');
  if (field && field.value !== field.defaultValue && !field.form.dataset.failed) field.form.requestSubmit();
});
document.addEventListener('input', event => {
  if (event.target.matches?.('.group-title-input')) delete event.target.form.dataset.failed;
});
document.addEventListener('submit', async event => {
  const form = event.target;
  if (!form.matches?.('.group-title-editor')) return;
  event.preventDefault(); event.stopImmediatePropagation();
  if (form.dataset.pending || uiVersion.isOutdated()) return;
  const field = form.elements.name, error = form.querySelector('[role=alert]');
  if (field.value === field.defaultValue) { clearTitleDirty(form); return; }
  const revision = form.elements.revision.value;
  const inspector = form.closest('[data-inspector]');
  const saveContext = inspector.querySelector('.dialog-footer button[type=submit]');
  form.dataset.pending = 'true';
  field.readOnly = true;
  saveContext.disabled = true;
  error.hidden = true;
  uiVersion.beginRequest();
  try {
    const response = await fetch(form.action, {method:'POST', credentials:'same-origin',
      headers:uiVersion.headers({'Content-Type':'application/x-www-form-urlencoded'}),
      body:new URLSearchParams(new FormData(form))});
    if (!uiVersion.inspectResponse(response)) return;
    const content = new DOMParser().parseFromString(await response.text(), 'text/html');
    const updated = content.querySelector('[data-group-revision][data-inspector]');
    if (!response.ok) {
      if (updated) form.elements.revision.value = updated.dataset.groupRevision;
      throw Error(content.querySelector('.conflict-state > p')?.textContent || 'Name could not be saved. Try again.');
    }
    const name = content.querySelector('.group-title-input')?.value;
    if (!updated || name === undefined) throw Error('Save could not be confirmed. Reload before retrying.');
    field.value = field.defaultValue = name;
    inspector.querySelector('#inspector-title').textContent = name;
    inspector.dataset.groupRevision = updated.dataset.groupRevision;
    inspector.querySelectorAll('input[name=revision]').forEach(input => {
      if (input.value === revision) input.value = updated.dataset.groupRevision;
    });
    clearTitleDirty(form);
    delete form.dataset.failed;
  } catch (failure) {
    form.dataset.failed = 'true';
    error.textContent = failure.message;
    error.hidden = false;
  } finally {
    delete form.dataset.pending;
    field.readOnly = false;
    saveContext.disabled = uiVersion.isOutdated();
    uiVersion.endRequest();
  }
}, true);
