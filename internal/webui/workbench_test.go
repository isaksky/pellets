package webui

import (
	"context"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pellets/internal/domain"
	"pellets/internal/storage"
	"pellets/internal/storage/sqlite"
)

func workbenchFixture(t *testing.T) (handlerFixture, storage.Project, int64, int64) {
	t.Helper()
	f := newHandlerFixture(t, 2)
	for _, path := range []string{"linked", "project1/.git/worktrees/linked"} {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(f.databasePath), path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sqlite.OpenProjectDatabase(context.Background(), f.databasePath)
	if err != nil {
		t.Fatal(err)
	}
	project, _, err := db.RegisterProject(context.Background(), storage.ProjectRegistration{Code: "project1", GitCommonDir: domain.LocalPath{Value: "project1/.git", Relative: true}, WorkspaceRoot: domain.LocalPath{Value: "linked", Relative: true}, GitDir: domain.LocalPath{Value: "project1/.git/worktrees/linked", Relative: true}})
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	return f, project, project.Workspaces[0].ID, project.Workspaces[1].ID
}

func addWorkbenchPellet(t *testing.T, f handlerFixture, p storage.Project, title string, group *string, status domain.PelletStatus) storage.Pellet {
	t.Helper()
	pellet, err := f.application.CreatePellet(context.Background(), p, storage.NewPellet{Title: title, Group: group, Status: status})
	if err != nil {
		t.Fatal(err)
	}
	return pellet
}

func startWorkbenchPellet(t *testing.T, f handlerFixture, p storage.Project, pellet storage.Pellet, workspace int64) storage.Pellet {
	t.Helper()
	result, err := f.application.TransitionPellet(context.Background(), p, pellet.Reference, storage.PelletVersion(pellet), storage.PelletLifecycleRequest{Operation: storage.PelletStart}, workspace)
	if err != nil {
		t.Fatal(err)
	}
	return result.Pellet
}

var queueRowPattern = regexp.MustCompile(`<article\b[^>]*data-row-id="(project[0-9]+-[0-9]+)"`)

func workbenchRows(t *testing.T, f handlerFixture, path string) []string {
	t.Helper()
	response := performRequest(f.handler, http.MethodGet, path, "", nil)
	if response.Code != 200 {
		t.Fatalf("GET %s: %d %s", path, response.Code, response.Body.String())
	}
	rows := []string{}
	for _, match := range queueRowPattern.FindAllStringSubmatch(visibleQueueMarkup(response.Body.String()), -1) {
		rows = append(rows, match[1])
	}
	return rows
}

func TestWorkbenchWorkspaceQueueShowsOwnedWork(t *testing.T) {
	f, p, main, linked := workbenchFixture(t)
	web := "web-ui"
	a := addWorkbenchPellet(t, f, p, "web open", &web, domain.PelletOpen)
	b := addWorkbenchPellet(t, f, p, "owned by main", nil, domain.PelletOpen)
	c := addWorkbenchPellet(t, f, p, "owned by linked", nil, domain.PelletOpen)
	startWorkbenchPellet(t, f, p, b, main)
	startWorkbenchPellet(t, f, p, c, linked)
	base := "/projects/project1/tasks"
	if got := workbenchRows(t, f, base); !slices.Equal(got, []string{a.Reference.String(), b.Reference.String(), c.Reference.String()}) {
		t.Fatalf("default active queue: %v", got)
	}
	if got := workbenchRows(t, f, base+"?workspace="+strconv.FormatInt(main, 10)); !slices.Equal(got, []string{b.Reference.String()}) {
		t.Fatalf("main workspace queue: %v", got)
	}
	if got := workbenchRows(t, f, base+"?workspace="+strconv.FormatInt(linked, 10)); !slices.Equal(got, []string{c.Reference.String()}) {
		t.Fatalf("linked workspace queue: %v", got)
	}
	response := performRequest(f.handler, http.MethodGet, base+"?workspace="+strconv.FormatInt(f.projects[1].Workspaces[0].ID, 10), "", nil)
	if response.Code != 404 {
		t.Fatalf("foreign workspace view: %d", response.Code)
	}
}

func TestWorkbenchClearFiltersPreservesQueueContext(t *testing.T) {
	f, project, _, linked := workbenchFixture(t)
	web, other := "web-ui", "other"
	webPellet := addWorkbenchPellet(t, f, project, "Zulu web", &web, domain.PelletOpen)
	otherPellet := addWorkbenchPellet(t, f, project, "Alpha other", &other, domain.PelletOpen)
	webPellet = startWorkbenchPellet(t, f, project, webPellet, linked)
	clearLink := regexp.MustCompile(`href="([^"]+)"[^>]*>Clear filters</a>`)
	for _, tc := range []struct {
		name      string
		workspace int64
		rows      []string
	}{
		{"workspace queue", linked, []string{webPellet.Reference.String()}},
		{"shared project queue", 0, []string{webPellet.Reference.String(), otherPellet.Reference.String()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := url.Values{"sort": {"title"}, "direction": {"desc"}, "q": {"no match"}, "status": {"closed"}, "group": {encodeGroup(&other)}, "external_id": {"exact-filter"}}
			if tc.workspace != 0 {
				query.Set("workspace", strconv.FormatInt(tc.workspace, 10))
			}
			response := performRequest(f.handler, http.MethodGet, "/projects/project1/tasks?"+query.Encode(), "", nil)
			if response.Code != http.StatusOK {
				t.Fatalf("filtered page: %d %s", response.Code, response.Body.String())
			}
			match := clearLink.FindStringSubmatch(response.Body.String())
			if len(match) != 2 {
				t.Fatal("clear filters link missing")
			}
			clearURL, err := url.Parse(html.UnescapeString(match[1]))
			if err != nil {
				t.Fatal(err)
			}
			wantQuery := url.Values{"sort": {"title"}, "direction": {"desc"}}
			if tc.workspace != 0 {
				wantQuery.Set("workspace", strconv.FormatInt(tc.workspace, 10))
			}
			if clearURL.Path != "/projects/project1/tasks" || clearURL.Query().Encode() != wantQuery.Encode() {
				t.Fatalf("clear filters destination: %s; want queue context %s", clearURL, wantQuery.Encode())
			}
			if rows := workbenchRows(t, f, clearURL.String()); !slices.Equal(rows, tc.rows) {
				t.Fatalf("cleared queue rows: %v; want %v", rows, tc.rows)
			}
		})
	}
}

func TestWorkbenchCheckpointScopesSurviveFilters(t *testing.T) {
	f, p, _, _ := workbenchFixture(t)
	web, other := "web-ui", "other"
	a := addWorkbenchPellet(t, f, p, "Zulu web target", &web, domain.PelletOpen)
	unrelated := addWorkbenchPellet(t, f, p, "Unrelated intervening", &other, domain.PelletOpen)
	b := addWorkbenchPellet(t, f, p, "Alpha other target", &other, domain.PelletOpen)
	cp, err := f.application.CreatePellet(context.Background(), p, storage.NewPellet{Kind: domain.PelletReviewCheckpoint, Title: "Middle review", ReviewTargets: []domain.PelletReference{a.Reference, b.Reference}})
	if err != nil {
		t.Fatal(err)
	}
	base := "/projects/project1/tasks?status=active"
	got := workbenchRows(t, f, base+"&group="+encodeGroup(&web)+"&sort=title&direction=asc")
	if !slices.Equal(got, []string{cp.Reference.String(), a.Reference.String()}) {
		t.Fatalf("filtered scope insertion/sort: %v", got)
	}
	if slices.Contains(got, unrelated.Reference.String()) {
		t.Fatal("adjacent unrelated pellet included")
	}
	response := performRequest(f.handler, http.MethodGet, base, "", nil)
	if !strings.Contains(response.Body.String(), `data-scope="`+a.Reference.String()+" "+b.Reference.String()+`"`) || !strings.Contains(response.Body.String(), `class="scope-count">2 pellets`) {
		t.Fatal("exact scope count lost")
	}
	// Metadata drift does not change the checkpoint's saved scope snapshot.
	if _, err = f.application.UpdatePellet(context.Background(), p, a.Reference, storage.PelletVersion(a), storage.PelletChanges{Group: storage.NullableTextChange{Set: true, Value: &other}}); err != nil {
		t.Fatal(err)
	}
	preserved, err := f.application.Pellet(context.Background(), p, cp.Reference)
	if err != nil || *preserved.Checkpoint.Targets[0].Group != web || preserved.Checkpoint.Targets[0].Reason != "target_incomplete" {
		t.Fatalf("scope changed: %+v %v", preserved, err)
	}
}

func ptrString(value string) *string { return &value }

func TestWorkbenchRemovedCheckpointsRemainDiscoverableForRestore(t *testing.T) {
	f, p, _, _ := workbenchFixture(t)
	target := addWorkbenchPellet(t, f, p, "target", nil, domain.PelletOpen)
	cp, err := f.application.CreatePellet(context.Background(), p, storage.NewPellet{Kind: domain.PelletReviewCheckpoint, Title: "Review removable", ReviewTargets: []domain.PelletReference{target.Reference}})
	if err != nil {
		t.Fatal(err)
	}
	removed, err := f.application.RemoveCheckpoint(context.Background(), p, cp.Reference, storage.PelletVersion(cp))
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{"", "?status=active"} {
		if got := workbenchRows(t, f, "/projects/project1/tasks"+query); slices.Contains(got, cp.Reference.String()) {
			t.Fatalf("removed checkpoint remained in queue: %v", got)
		}
	}
	if got := workbenchRows(t, f, "/projects/project1/tasks?status=all"); !slices.Contains(got, cp.Reference.String()) {
		t.Fatal("All states must include removed reviews")
	}
	if got := workbenchRows(t, f, "/projects/project1/tasks?status=maybe_later"); !slices.Equal(got, []string{cp.Reference.String()}) {
		t.Fatalf("removed checkpoint cannot be found for restore: %v", got)
	}
	response := performRequest(f.handler, http.MethodGet, "/projects/project1/tasks?status=maybe_later", "", nil)
	if !strings.Contains(response.Body.String(), `class="review-status">Removed</span>`) {
		t.Fatal("removed checkpoint presented as pending review")
	}
	if _, err := f.application.RestoreCheckpoint(context.Background(), p, removed.Reference, storage.PelletVersion(removed)); err != nil {
		t.Fatal(err)
	}
	if got := workbenchRows(t, f, "/projects/project1/tasks"); !slices.Equal(got, []string{target.Reference.String(), cp.Reference.String()}) {
		t.Fatalf("restore did not restore queue position: %v", got)
	}
}

func TestWorkbenchInsertionContextIgnoresDisplayFiltersAndSort(t *testing.T) {
	f, p, _, _ := workbenchFixture(t)
	web, other := "web-ui", "other"
	a := addWorkbenchPellet(t, f, p, "Zulu", &web, domain.PelletOpen)
	b := addWorkbenchPellet(t, f, p, "Alpha", &other, domain.PelletOpen)
	addWorkbenchPellet(t, f, p, "Deferred", nil, domain.PelletMaybeLater)
	cp, err := f.application.CreatePellet(context.Background(), p, storage.NewPellet{Kind: domain.PelletReviewCheckpoint, Title: "Review", ReviewTargets: []domain.PelletReference{a.Reference}})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, testOrigin+"/projects/project1/tasks?sort=reference&direction=desc&group="+encodeGroup(&web)+"&q=Zulu", nil)
	h := handler{application: f.application}
	data, err := h.loadPage(request, p.Code, "tasks", []string{"projects", p.Code, "tasks"})
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, row := range data.QueueContext {
		got = append(got, row.Pellet.Reference.String())
	}
	if !slices.Equal(got, []string{a.Reference.String(), cp.Reference.String(), b.Reference.String()}) {
		t.Fatalf("insertion context derived from displayed order: %v", got)
	}
	if len(data.ScopeCandidates) != 3 {
		t.Fatalf("scope editor lost filtered/deferred ordinary candidates: %+v", data.ScopeCandidates)
	}
}

func TestWorkbenchNavigationShowsOwnership(t *testing.T) {
	f, p, main, _ := workbenchFixture(t)
	pellet := addWorkbenchPellet(t, f, p, "Owned pellet", nil, domain.PelletOpen)
	startWorkbenchPellet(t, f, p, pellet, main)
	response := performRequest(f.handler, http.MethodGet, "/projects/project1/tasks?workspace="+strconv.FormatInt(main, 10), "", nil)
	body := response.Body.String()
	nav := regexp.MustCompile(`<nav aria-label="Workspaces">(.*?)</nav>`).FindString(body)
	if !strings.Contains(nav, "workspace-dot busy") || !strings.Contains(nav, "Working on "+pellet.Reference.String()) {
		t.Fatalf("ownership missing from navigation: %s", nav)
	}
	switcher := regexp.MustCompile(`<details class="switcher" id="view-switcher">(.*?)</details>`).FindString(body)
	if !strings.Contains(switcher, "Working on "+pellet.Reference.String()) {
		t.Fatalf("ownership missing from view switcher: %s", switcher)
	}
	if !strings.Contains(body, `title="Repository location: `+html.EscapeString(filepath.ToSlash(filepath.Join(f.application.Database.Root, "project1")))) {
		t.Fatal("navigation lost the absolute repository location")
	}
	owned, err := f.application.Pellet(context.Background(), p, pellet.Reference)
	if err != nil || owned.Workspace == nil || owned.Workspace.ID != main || owned.Status != domain.PelletInProgress {
		t.Fatalf("navigation changed ownership: %+v %v", owned, err)
	}
}
