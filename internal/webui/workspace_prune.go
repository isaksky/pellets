package webui

import (
	"net/http"
	"net/url"

	"pellets/internal/app"
	"pellets/internal/storage"
)

func (h *handler) pruneWorkspaces(w http.ResponseWriter, r *http.Request, project storage.Project) {
	writer, ok := h.application.Writer.(storage.WorkspacePruner)
	if !ok {
		h.renderError(w, 503, requestError("workspace pruning is unavailable"), nil)
		return
	}
	result, err := app.PruneWorkspaces(r.Context(), h.application.Database, project, writer, false)
	if err != nil {
		h.renderError(w, statusForError(err), err, nil)
		return
	}
	h.hub.broadcast()
	pageRequest := r.Clone(r.Context())
	pageRequest.Method = http.MethodGet
	pageRequest.URL = &url.URL{Path: "/projects/" + url.PathEscape(project.Code) + "/workspaces"}
	data, err := h.loadPage(pageRequest, project.Code, "workspaces", pathSegments(pageRequest.URL.Path))
	if err != nil {
		h.renderError(w, statusForError(err), err, nil)
		return
	}
	data.PruneResult = &result
	if _, ok := w.(*datastarResponse); ok {
		h.render(w, 200, "app-content", data)
	} else {
		http.Redirect(w, r, data.CurrentURL, http.StatusSeeOther)
	}
}
