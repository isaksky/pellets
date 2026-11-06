package webui

import (
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func statusSymbol(value domain.PelletStatus) string {
	switch value {
	case domain.PelletInProgress:
		return "◐"
	case domain.PelletClosed:
		return "●"
	case domain.PelletMaybeLater:
		return "◌"
	default:
		return "○"
	}
}

// Selecting a workspace narrows the queue to the work it has claimed.
// Checkpoint membership comes only from persisted explicit target identities.
func (h *handler) prepareWorkbench(request *http.Request, data *pageData) error {
	if raw := request.URL.Query().Get("workspace"); raw != "" {
		id, err := strconv.ParseInt(raw, 10, 64)
		found := false
		for _, w := range data.Workspaces {
			if w.ID == id {
				found = true
			}
		}
		if err != nil || !found {
			return domain.NewError(domain.NotFound, "workspace_not_registered", "the workspace does not belong to this project", nil)
		}
		data.SelectedWorkspace = id
	}
	sortState := storage.WebPelletSort{Column: storage.WebPelletSortColumn(data.Filters.Sort), Direction: storage.WebPelletSortDirection(data.Filters.Direction)}
	clearQuery := url.Values{}
	if data.SelectedWorkspace != 0 {
		clearQuery.Set("workspace", strconv.FormatInt(data.SelectedWorkspace, 10))
	}
	data.ClearFiltersURL = taskURL(data.Project.Code, clearQuery, "", sortState)
	for i := range data.Workspaces {
		w := &data.Workspaces[i]
		// TasksURL may include normalized sort settings.
		u, _ := url.Parse(data.TasksURL)
		q := u.Query()
		q.Set("workspace", strconv.FormatInt(w.ID, 10))
		u.RawQuery = q.Encode()
		w.URL = u.String()
		if w.ID == data.SelectedWorkspace {
			data.WorkspaceName, data.WorkspaceRoot = w.Name, w.FullRoot
		}
	}
	for _, w := range data.Workspaces {
		if w.Main || w.ID == data.SelectedWorkspace || w.ActivePellet != "" {
			data.NavigationWorkspaces = append(data.NavigationWorkspaces, w)
		}
	}
	clearGroup := *request.URL
	groupQuery := clearGroup.Query()
	groupQuery.Del("group")
	groupQuery.Del("datastar")
	clearGroup.RawQuery = groupQuery.Encode()
	data.ClearGroupURL = clearGroup.RequestURI()
	all, err := h.application.Pellets(request.Context(), data.Project, storage.WebPelletFilters{Sort: sortState})
	if err != nil {
		return err
	}
	for _, p := range all {
		if p.Status == domain.PelletOpen || p.Status == domain.PelletInProgress {
			data.ProjectQueueCount++
		}
		if (p.Status == domain.PelletOpen || p.Status == domain.PelletInProgress) && (p.Checkpoint == nil || !p.Checkpoint.Removed) {
			data.QueueContext = append(data.QueueContext, makePelletViews([]storage.Pellet{p}, data.Project.Code, request.URL.Query(), "", storage.WebPelletSort{})[0])
		}
		if p.Kind == domain.PelletOrdinary {
			data.ScopeCandidates = append(data.ScopeCandidates, makePelletViews([]storage.Pellet{p}, data.Project.Code, request.URL.Query(), "", storage.WebPelletSort{})[0])
		}
	}
	sort.SliceStable(data.QueueContext, func(i, j int) bool {
		a, b := data.QueueContext[i].Pellet, data.QueueContext[j].Pellet
		if a.Priority == nil {
			return false
		}
		if b.Priority == nil {
			return true
		}
		if *a.Priority == *b.Priority {
			return a.Reference.Number < b.Reference.Number
		}
		return *a.Priority < *b.Priority
	})
	if data.Area != "tasks" {
		return nil
	}
	current := make(map[int64]storage.Pellet, len(all))
	order := make(map[int64]int, len(all))
	for i, p := range all {
		current[p.Reference.Number] = p
		order[p.Reference.Number] = i
	}
	ownedBySelected := func(p storage.Pellet) bool {
		return data.SelectedWorkspace == 0 || (p.Workspace != nil && p.Workspace.ID == data.SelectedWorkspace)
	}
	visible := map[string]bool{}
	ordinary := map[string]bool{}
	for _, p := range data.Pellets {
		if workbenchStatusMatches(data.Filters.Status, p.Pellet.Status) && p.Pellet.Kind == domain.PelletOrdinary && ownedBySelected(p.Pellet) {
			visible[p.Pellet.Reference.String()] = true
			ordinary[p.Pellet.Reference.String()] = true
		}
	}
	removedHidden := func(p storage.Pellet) bool {
		return p.Checkpoint != nil && p.Checkpoint.Removed && data.Filters.Status != "maybe_later" && data.Filters.Status != "all"
	}
	selected := data.Pellets[:0]
	for _, p := range data.Pellets {
		if !workbenchStatusMatches(data.Filters.Status, p.Pellet.Status) || removedHidden(p.Pellet) {
			continue
		}
		if p.Pellet.Kind == domain.PelletOrdinary {
			if visible[p.Pellet.Reference.String()] {
				selected = append(selected, p)
			}
			continue
		}
		if p.Pellet.Checkpoint != nil {
			for _, target := range p.Pellet.Checkpoint.Targets {
				if ordinary[target.Reference] {
					visible[p.Pellet.Reference.String()] = true
				}
			}
		}
		if data.SelectedWorkspace == 0 || visible[p.Pellet.Reference.String()] || ownedBySelected(p.Pellet) {
			selected = append(selected, p)
		}
	}
	// A metadata filter must not hide a checkpoint whose exact scope intersects
	// visible ordinary work. Status filtering continues to apply to checkpoints.
	existing := map[string]bool{}
	for _, p := range selected {
		existing[p.Pellet.Reference.String()] = true
	}
	for _, p := range all {
		if p.Checkpoint == nil || removedHidden(p) || existing[p.Reference.String()] || !workbenchStatusMatches(data.Filters.Status, p.Status) {
			continue
		}
		intersects := false
		for _, t := range p.Checkpoint.Targets {
			if ordinary[t.Reference] {
				intersects = true
			}
		}
		if intersects {
			selected = append(selected, makePelletViews([]storage.Pellet{p}, data.Project.Code, request.URL.Query(), "", storage.WebPelletSort{})[0])
		}
	}
	data.Pellets = selected
	sort.SliceStable(data.Pellets, func(i, j int) bool {
		return order[data.Pellets[i].Pellet.Reference.Number] < order[data.Pellets[j].Pellet.Reference.Number]
	})
	for i := range data.Pellets {
		p := &data.Pellets[i]
		if p.Pellet.Workspace != nil {
			for _, workspace := range data.Workspaces {
				if workspace.ID == p.Pellet.Workspace.ID {
					p.OwnerName = workspace.Name
					break
				}
			}
		}
		if p.Pellet.Checkpoint == nil {
			data.ResultPellets++
			continue
		}
		data.ResultReviews++
		refs := []string{}
		for _, target := range p.Pellet.Checkpoint.Targets {
			refs = append(refs, target.Reference)
			member := checkpointTargetView{Reference: target.Reference, Title: target.Title, Reason: checkpointTargetReason(target)}
			if live, ok := current[target.Number]; ok {
				member.URL = taskURL(data.Project.Code, request.URL.Query(), live.Reference.String(), sortState)
				member.Status = statusLabel(string(live.Status))
				member.Hidden = !ordinary[target.Reference]
				if member.Hidden {
					p.ScopeHidden++
				}
			} else {
				member.Status = "Purged"
			}
			p.ScopeTargets = append(p.ScopeTargets, member)
		}
		p.ScopeRefs = strings.Join(refs, " ")
		p.ScopeTotal = len(refs)
	}
	h.prepareCheckpointRows(data)
	return nil
}

func workbenchStatusMatches(filter string, status domain.PelletStatus) bool {
	switch filter {
	case "", "active":
		return status == domain.PelletOpen || status == domain.PelletInProgress
	case "all":
		return true
	default:
		return string(status) == filter
	}
}
