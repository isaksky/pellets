package sqlite

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"testing"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func groupFixture(t *testing.T) (pelletRepositoryFixture, *PelletRepository, *GroupRepository) {
	t.Helper()
	f := newPelletRepositoryFixture(t)
	q := f.open(t)
	t.Cleanup(func() { q.Close() })
	g, err := OpenGroupRepository(context.Background(), f.path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { g.Close() })
	return f, q, g
}
func mustGroup(t *testing.T, g *GroupRepository, p storage.Project, name string) storage.Group {
	t.Helper()
	result, err := g.CreateGroup(context.Background(), p, name)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestGroupExplicitCreationIsAtomicAndRejectsConcurrentDuplicates(t *testing.T) {
	t.Parallel()
	f, _, r := groupFixture(t)
	ctx := context.Background()
	const count = 6
	errs := make(chan error, count)
	var wg sync.WaitGroup
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := r.CreateGroupWithContext(ctx, f.main.Project, "explicit", "# Initial\n```mermaid\nflowchart LR\nA --> B\n```\n")
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	successes := 0
	for err := range errs {
		if err == nil {
			successes++
		} else {
			assertDomainErrorCode(t, err, "group_name_conflict")
		}
	}
	if successes != 1 {
		t.Fatalf("successful creates: %d", successes)
	}
	g := mustGroup(t, r, f.main.Project, "explicit")
	if g.Context == "" || g.Revision != 1 {
		t.Fatalf("partial create: %+v", g)
	}
	_, err := r.CreateGroupWithContext(ctx, f.main.Project, "explicit", "replacement")
	assertDomainErrorCode(t, err, "group_name_conflict")
	if got := mustGroup(t, r, f.main.Project, "explicit"); got != g {
		t.Fatalf("duplicate wrote context: %+v", got)
	}
	_, err = r.CreateGroupWithContext(ctx, f.main.Project, "invalid", string([]byte{0xff}))
	assertDomainErrorCode(t, err, "invalid_group_context")
	groups, err := r.ListGroups(ctx, f.main.Project)
	if err != nil || len(groups) != 1 {
		t.Fatalf("invalid payload left a group: %+v %v", groups, err)
	}
	foreign, err := r.CreateGroupWithContext(ctx, f.other.Project, "explicit", "foreign")
	if err != nil || foreign.ID == g.ID || foreign.Context != "foreign" {
		t.Fatalf("foreign create: %+v %v", foreign, err)
	}
}

func TestGroupsIdentityContextValidationAndStaleEdits(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, _, r := groupFixture(t)
	a := mustGroup(t, r, f.main.Project, " Exact\nΩ ")
	b := mustGroup(t, r, f.main.Project, " exact\nΩ ")
	c := mustGroup(t, r, f.other.Project, a.Name)
	if a.ID == b.ID || a.ID == c.ID || a.Context != "" || a.Revision != 1 {
		t.Fatalf("invalid groups: %+v %+v %+v", a, b, c)
	}
	markdown := "# Shared context\n\n**Raw** <script>text</script>\r\nΩ\x00"
	edited, err := r.EditGroupContext(ctx, f.main.Project, a.ID, a.Revision, markdown)
	if err != nil || edited.Context != markdown || edited.Revision != 2 || edited.CreatedAt != a.CreatedAt || edited.UpdatedAt.Before(a.UpdatedAt) {
		t.Fatalf("edit: %+v %v", edited, err)
	}
	replay := mustGroup(t, r, f.main.Project, a.Name)
	if !reflect.DeepEqual(replay, edited) {
		t.Fatal("create replaced existing context")
	}
	_, err = r.EditGroupContext(ctx, f.main.Project, a.ID, a.Revision, "lost update")
	assertDomainErrorCode(t, err, "group_revision_conflict")
	_, err = r.RenameGroup(ctx, f.main.Project, a.ID, a.Revision, "renamed")
	assertDomainErrorCode(t, err, "group_revision_conflict")
	_, err = r.ReadGroup(ctx, f.other.Project, a.ID)
	assertDomainErrorCode(t, err, "group_not_found")
	for _, text := range []string{string([]byte{0xff}), strings.Repeat("x", storage.MaxGroupContextBytes+1)} {
		_, err = r.EditGroupContext(ctx, f.main.Project, a.ID, edited.Revision, text)
		assertDomainErrorCode(t, err, "invalid_group_context")
	}
	limit := strings.Repeat("Ω", storage.MaxGroupContextBytes/2)
	edited, err = r.EditGroupContext(ctx, f.main.Project, a.ID, edited.Revision, limit)
	if err != nil || edited.Context != limit {
		t.Fatalf("limit: %v", err)
	}
	edited, err = r.EditGroupContext(ctx, f.main.Project, a.ID, edited.Revision, "")
	if err != nil || edited.Context != "" {
		t.Fatalf("empty: %v", err)
	}
	for _, name := range []string{"", string([]byte{0xff})} {
		_, err = r.CreateGroup(ctx, f.main.Project, name)
		assertDomainErrorCode(t, err, "invalid_group_name")
	}
	groups, err := r.ListGroups(ctx, f.main.Project)
	if err != nil || len(groups) != 2 || groups[0].Name != a.Name {
		t.Fatalf("groups: %+v %v", groups, err)
	}
}

func TestGroupConcurrentCreationAndOptimisticWriters(t *testing.T) {
	t.Parallel()
	f, q, r := groupFixture(t)
	ctx := context.Background()
	const count = 8
	repos := make([]*GroupRepository, count)
	for i := range repos {
		var err error
		repos[i], err = OpenGroupRepository(ctx, f.path)
		if err != nil {
			t.Fatal(err)
		}
		defer repos[i].Close()
	}
	var wg sync.WaitGroup
	results := make(chan storage.Group, count)
	errs := make(chan error, count)
	for _, repo := range repos {
		wg.Add(1)
		go func(repo *GroupRepository) {
			defer wg.Done()
			g, err := repo.CreateGroup(ctx, f.main.Project, "concurrent")
			results <- g
			errs <- err
		}(repo)
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	g := mustGroup(t, r, f.main.Project, "concurrent")
	for got := range results {
		if got.ID != g.ID {
			t.Fatalf("duplicate identity: %+v", got)
		}
	}
	// Implicit creation uses the same unique record and keeps its context.
	g, err := r.EditGroupContext(ctx, f.main.Project, g.ID, g.Revision, "preserved")
	if err != nil {
		t.Fatal(err)
	}
	p, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "member", Group: &g.Name})
	if err != nil || p.GroupID == nil || *p.GroupID != g.ID {
		t.Fatalf("member: %+v %v", p, err)
	}
	errs = make(chan error, count)
	for _, repo := range repos {
		wg.Add(1)
		go func(repo *GroupRepository) {
			defer wg.Done()
			_, err := repo.EditGroupContext(ctx, f.main.Project, g.ID, g.Revision, "one writer")
			errs <- err
		}(repo)
	}
	wg.Wait()
	close(errs)
	successes := 0
	for err := range errs {
		if err == nil {
			successes++
		} else {
			assertDomainErrorCode(t, err, "group_revision_conflict")
		}
	}
	if successes != 1 {
		t.Fatalf("successful writers: %d", successes)
	}
}

func TestGroupRenamePreservesMembershipAndEmptyGroups(t *testing.T) {
	t.Parallel()
	f, q, r := groupFixture(t)
	ctx := context.Background()
	reader, err := OpenWebReader(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	name := " old Ω "
	g := mustGroup(t, r, f.main.Project, name)
	g, err = r.EditGroupContext(ctx, f.main.Project, g.ID, g.Revision, "# Durable context")
	if err != nil {
		t.Fatal(err)
	}
	foreign := mustGroup(t, r, f.other.Project, name)
	var members []storage.Pellet
	for i, status := range []domain.PelletStatus{domain.PelletOpen, domain.PelletInProgress, domain.PelletClosed, domain.PelletMaybeLater} {
		p, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "member", Group: &name})
		if err != nil {
			t.Fatal(err)
		}
		switch status {
		case domain.PelletInProgress:
			p = transitionReviewTest(t, q, f.linked, p, storage.PelletStart)
		case domain.PelletClosed:
			p = transitionReviewTest(t, q, f.main, p, storage.PelletClose)
		case domain.PelletMaybeLater:
			p = transitionReviewTest(t, q, f.main, p, storage.PelletDefer)
		}
		if p.GroupID == nil || *p.GroupID != g.ID {
			t.Fatalf("member %d has no stable relation", i)
		}
		members = append(members, p)
	}
	renamed, err := r.RenameGroup(ctx, f.main.Project, g.ID, g.Revision, "new Ω")
	if err != nil || renamed.ID != g.ID || renamed.Context != g.Context || renamed.Revision != g.Revision+1 || renamed.CreatedAt != g.CreatedAt {
		t.Fatalf("rename: %+v %v", renamed, err)
	}
	for _, before := range members {
		after, err := q.ReadPellet(ctx, f.main, before.Reference)
		if err != nil || after.GroupID == nil || *after.GroupID != g.ID || *after.Group != renamed.Name || after.Status != before.Status || !reflect.DeepEqual(after.Workspace, before.Workspace) || !reflect.DeepEqual(after.Priority, before.Priority) || after.ImplementationRevision != before.ImplementationRevision+1 {
			t.Fatalf("membership changed: %+v %v", after, err)
		}
	}
	unchanged, err := r.ReadGroup(ctx, f.other.Project, foreign.ID)
	if err != nil || unchanged.Name != name {
		t.Fatalf("foreign: %+v %v", unchanged, err)
	}
	collision := mustGroup(t, r, f.main.Project, "collision")
	_, err = r.RenameGroup(ctx, f.main.Project, g.ID, renamed.Revision, collision.Name)
	assertDomainErrorCode(t, err, "group_name_conflict")
	_, err = r.RenameGroup(ctx, f.main.Project, g.ID, renamed.Revision, "")
	assertDomainErrorCode(t, err, "invalid_group_name")
	got, err := r.ReadGroup(ctx, f.main.Project, g.ID)
	if err != nil || !reflect.DeepEqual(got, renamed) {
		t.Fatalf("failed rename wrote state: %+v %v", got, err)
	}
	oldFilter, err := q.ListPellets(ctx, f.main, storage.PelletListOptions{Group: &name, All: true})
	if err != nil || len(oldFilter) != 0 {
		t.Fatalf("old filter: %+v %v", oldFilter, err)
	}
	newFilter, err := q.ListPellets(ctx, f.main, storage.PelletListOptions{Group: &renamed.Name, All: true})
	if err != nil || len(newFilter) != 4 {
		t.Fatalf("new filter: %+v %v", newFilter, err)
	}
	for _, p := range members {
		owner := f.main
		if p.Status == domain.PelletInProgress {
			owner = f.linked
		}
		_, err = q.UpdatePellet(ctx, owner, p.Reference, storage.PelletChanges{Group: storage.NullableTextChange{Set: true}})
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.PurgeClosedPellets(ctx, f.main.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	empty, err := r.ReadGroup(ctx, f.main.Project, g.ID)
	if err != nil || empty.Context != g.Context {
		t.Fatalf("empty group lost: %+v %v", empty, err)
	}
	groups, err := reader.ListWebGroups(ctx, f.main.Project)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, n := range groups {
		if n != nil {
			names = append(names, *n)
		}
	}
	if !reflect.DeepEqual(names, []string{"collision", "new Ω"}) {
		t.Fatalf("web groups: %q", names)
	}
	assertQueryInt(t, q.db, "SELECT COUNT(*) FROM pragma_foreign_key_check", 0)
}

func TestGroupRenamePreservesAddReplayNames(t *testing.T) {
	t.Parallel()
	f, _, _ := groupFixture(t)
	ctx := context.Background()
	reader, err := OpenWebReader(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := OpenWebWriter(ctx, f.path)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	groups := &GroupRepository{db: writer.db}
	g := mustGroup(t, groups, f.main.Project, " exact\ngroup ")
	request := "group-request"
	original, err := writer.CreateWebPellet(ctx, f.main.Project, storage.NewPellet{Title: "replayed", Group: &g.Name, RequestID: &request})
	if err != nil {
		t.Fatal(err)
	}
	renamed, err := groups.RenameGroup(ctx, f.main.Project, g.ID, g.Revision, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := writer.CreateWebPellet(ctx, f.main.Project, storage.NewPellet{Title: "replayed", Group: &g.Name, RequestID: &request})
	if err != nil || !reflect.DeepEqual(original, replay) {
		t.Fatalf("replay was rewritten: %+v %v", replay, err)
	}
	assertQueryInt(t, writer.db, "SELECT count(*) FROM groups", 1)
	current, err := reader.ReadWebPellet(ctx, f.main.Project, original.Reference)
	if err != nil || *current.Group != renamed.Name || *current.GroupID != g.ID {
		t.Fatalf("live member: %+v %v", current, err)
	}
}

func TestGroupRenameRetainsCheckpointScope(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, q, groups := groupFixture(t)
	g := mustGroup(t, groups, f.main.Project, "captured")
	target, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "target", Group: &g.Name})
	if err != nil {
		t.Fatal(err)
	}
	completeReviewTarget(t, q, f.main, target)
	checkpoint := addReview(t, q, f.main, target)
	if !checkpoint.Checkpoint.Ready {
		t.Fatal("test checkpoint not ready")
	}
	member, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "active", Group: &g.Name})
	if err != nil {
		t.Fatal(err)
	}
	member = transitionReviewTest(t, q, f.main, member, storage.PelletStart)
	checkpointHistory := groupMigrationRows(t, q.db, "SELECT * FROM review_checkpoint_targets")
	renamed, err := groups.RenameGroup(ctx, f.main.Project, g.ID, g.Revision, "renamed")
	if err != nil {
		t.Fatal(err)
	}
	if groupMigrationRows(t, q.db, "SELECT * FROM review_checkpoint_targets") != checkpointHistory {
		t.Fatal("rename rewrote immutable checkpoint scope")
	}
	current, err := q.ReadPellet(ctx, f.main, checkpoint.Reference)
	if err != nil || !current.Checkpoint.Ready || current.Checkpoint.Targets[0].Reason != "ready" || *current.Checkpoint.Targets[0].Group != g.Name {
		t.Fatalf("checkpoint silently retargeted: %+v %v", current, err)
	}
	// Editing shared context is independent of a pellet's original task scope.
	before, err := q.ReadPellet(ctx, f.main, member.Reference)
	if err != nil {
		t.Fatal(err)
	}
	_, err = groups.EditGroupContext(ctx, f.main.Project, g.ID, renamed.Revision, "later context")
	if err != nil {
		t.Fatal(err)
	}
	after, err := q.ReadPellet(ctx, f.main, member.Reference)
	if err == nil && (after.GroupContext == nil || after.GroupContext.Context != "later context" || after.GroupContext.Revision != renamed.Revision+1) {
		t.Fatalf("detail did not observe current context: %+v", after.GroupContext)
	}
	before.GroupContext, after.GroupContext = nil, nil
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("context edit rewrote pellet: %+v %v", after, err)
	}
}

func TestGroupLastMemberPurgeKeepsContext(t *testing.T) {
	t.Parallel()
	f, q, groups := groupFixture(t)
	ctx := context.Background()
	loneName := "last member"
	last, err := q.CreatePellet(ctx, f.linked, storage.NewPellet{Title: "last", Group: &loneName})
	if err != nil {
		t.Fatal(err)
	}
	lone := mustGroup(t, groups, f.main.Project, loneName)
	lone, err = groups.EditGroupContext(ctx, f.main.Project, lone.ID, lone.Revision, "survives purge")
	if err != nil {
		t.Fatal(err)
	}
	transitionReviewTest(t, q, f.linked, last, storage.PelletClose)
	if _, err = q.PurgeClosedPellets(ctx, f.main.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	got, err := groups.ReadGroup(ctx, f.main.Project, lone.ID)
	if err != nil || !reflect.DeepEqual(got, lone) {
		t.Fatalf("purge lost context: %+v %v", got, err)
	}
}

func TestGroupImplicitCreatorsConvergeAndRejectForeignMembership(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, q, groups := groupFixture(t)
	const count = 6
	name := "implicit"
	writers := make([]*PelletRepository, count)
	members := make([]storage.Pellet, count)
	for i := range writers {
		writers[i] = f.open(t)
		defer writers[i].Close()
		var err error
		members[i], err = q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "editable"})
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i, w := range writers {
		wg.Add(1)
		go func(i int, w *PelletRepository) {
			defer wg.Done()
			var err error
			if i%2 == 0 {
				_, err = w.CreateWebPellet(ctx, f.main, storage.NewPellet{Title: "created", Group: &name})
			} else {
				_, err = w.UpdatePellet(ctx, f.main, members[i].Reference, storage.PelletChanges{Group: storage.NullableTextChange{Set: true, Value: &name}})
			}
			errs <- err
		}(i, w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	all, err := groups.ListGroups(ctx, f.main.Project)
	if err != nil || len(all) != 1 || all[0].Context != "" {
		t.Fatalf("implicit groups: %+v %v", all, err)
	}
	selected, err := q.ListPellets(ctx, f.main, storage.PelletListOptions{Group: &name})
	if err != nil || len(selected) != count {
		t.Fatalf("selected: %+v %v", selected, err)
	}
	for _, p := range selected {
		if p.GroupID == nil || *p.GroupID != all[0].ID {
			t.Fatalf("different identity: %+v", p)
		}
	}
	foreign := mustGroup(t, groups, f.other.Project, name)
	if _, err = q.db.Exec(`UPDATE pellets SET group_record_id=? WHERE project_id=? AND number=?`, foreign.ID, f.main.Project.ID, selected[0].Reference.Number); err == nil {
		t.Fatal("foreign group ID admitted")
	}
	if _, err = q.db.Exec(`UPDATE pellets SET group_record_id=NULL WHERE project_id=? AND number=?`, f.main.Project.ID, selected[0].Reference.Number); err == nil {
		t.Fatal("lost group relation admitted")
	}
	invalid := string([]byte{0xff})
	_, err = q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "invalid group", Group: &invalid})
	assertDomainErrorCode(t, err, "invalid_group_name")
	_, err = q.UpdatePellet(ctx, f.main, selected[0].Reference, storage.PelletChanges{Group: storage.NullableTextChange{Set: true, Value: &invalid}})
	assertDomainErrorCode(t, err, "invalid_group_name")
}

func groupErrorCode(err error) string {
	if err == nil {
		return ""
	}
	return domain.PublicError(err).Code
}

func TestGroupDeleteRequiresNoMembersAndCurrentRevision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, q, groups := groupFixture(t)
	name := "retired"
	member, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "member", Group: &name})
	if err != nil {
		t.Fatal(err)
	}
	g := mustGroup(t, groups, f.main.Project, name)
	if g, err = groups.EditGroupContext(ctx, f.main.Project, g.ID, g.Revision, "gone soon"); err != nil {
		t.Fatal(err)
	}
	assertMembers := func(want map[string]int64) {
		t.Helper()
		for _, dry := range []bool{true, false} {
			_, err := groups.DeleteGroup(ctx, f.main.Project, g.ID, g.Revision, storage.GroupDeleteOptions{DryRun: dry})
			public := domain.PublicError(err)
			if public.Code != "group_not_empty" || !reflect.DeepEqual(public.Details["members"], want) || public.Details["name"] != name {
				t.Fatalf("dry=%v: %#v", dry, public)
			}
		}
	}
	assertMembers(map[string]int64{"open": 1})
	transitionReviewTest(t, q, f.main, member, storage.PelletClose)
	assertMembers(map[string]int64{"closed": 1}) // Closed members still keep the group.
	if _, err = q.PurgeClosedPellets(ctx, f.main.Project, storage.PelletPurgeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err = groups.DeleteGroup(ctx, f.other.Project, g.ID, g.Revision, storage.GroupDeleteOptions{}); groupErrorCode(err) != "group_not_found" {
		t.Fatalf("foreign project delete: %v", err)
	}
	if _, err = groups.DeleteGroup(ctx, f.main.Project, g.ID, g.Revision-1, storage.GroupDeleteOptions{}); groupErrorCode(err) != "group_revision_conflict" {
		t.Fatalf("stale delete: %v", err)
	}
	preview, err := groups.DeleteGroup(ctx, f.main.Project, g.ID, g.Revision, storage.GroupDeleteOptions{DryRun: true})
	if err != nil || !reflect.DeepEqual(preview, g) {
		t.Fatalf("dry run: %+v %v", preview, err)
	}
	if still, err := groups.ReadGroup(ctx, f.main.Project, g.ID); err != nil || !reflect.DeepEqual(still, g) {
		t.Fatalf("dry run deleted: %+v %v", still, err)
	}
	deleted, err := groups.DeleteGroup(ctx, f.main.Project, g.ID, g.Revision, storage.GroupDeleteOptions{})
	if err != nil || !reflect.DeepEqual(deleted, g) {
		t.Fatalf("delete: %+v %v", deleted, err)
	}
	if _, err = groups.ReadGroup(ctx, f.main.Project, g.ID); groupErrorCode(err) != "group_not_found" {
		t.Fatalf("deleted group readable: %v", err)
	}
	// Implicit membership by the old name creates a new identity with no context.
	if _, err = q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "again", Group: &name}); err != nil {
		t.Fatal(err)
	}
	all, err := groups.ListGroups(ctx, f.main.Project)
	if err != nil || len(all) != 1 || all[0].ID <= g.ID || all[0].Name != name || all[0].Context != "" {
		t.Fatalf("recreated: %+v %v", all, err)
	}
}

func TestGroupPruneRemovesOnlyGroupsWithoutMembers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f, q, groups := groupFixture(t)
	used, closedOnly := "used", "closed only"
	if _, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "open", Group: &used}); err != nil {
		t.Fatal(err)
	}
	closed, err := q.CreatePellet(ctx, f.main, storage.NewPellet{Title: "closed", Group: &closedOnly})
	if err != nil {
		t.Fatal(err)
	}
	transitionReviewTest(t, q, f.main, closed, storage.PelletClose)
	empty := mustGroup(t, groups, f.main.Project, "b empty")
	documented, err := groups.CreateGroupWithContext(ctx, f.main.Project, "a documented", "context")
	if err != nil {
		t.Fatal(err)
	}
	foreign := mustGroup(t, groups, f.other.Project, "b empty")
	want := []storage.Group{documented, empty}
	plan, err := groups.PruneGroups(ctx, f.main.Project, storage.GroupPruneOptions{DryRun: true})
	if err != nil || !reflect.DeepEqual(plan, want) {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	// A preview made stale by an edit or a new empty group is not applied.
	stale := []storage.Group{documented, empty}
	stale[1].Revision++
	for _, expected := range [][]storage.Group{stale, {documented}} {
		if _, err = groups.PruneGroups(ctx, f.main.Project, storage.GroupPruneOptions{Expected: expected}); groupErrorCode(err) != "confirmation_changed" {
			t.Fatalf("stale prune: %v", err)
		}
	}
	if all, _ := groups.ListGroups(ctx, f.main.Project); len(all) != 4 {
		t.Fatalf("failed prune deleted: %+v", all)
	}
	pruned, err := groups.PruneGroups(ctx, f.main.Project, storage.GroupPruneOptions{Expected: plan})
	if err != nil || !reflect.DeepEqual(pruned, want) {
		t.Fatalf("prune: %+v %v", pruned, err)
	}
	all, err := groups.ListGroups(ctx, f.main.Project)
	if err != nil || len(all) != 2 || all[0].Name != closedOnly || all[1].Name != used {
		t.Fatalf("remaining: %+v %v", all, err)
	}
	if got, err := groups.ReadGroup(ctx, f.other.Project, foreign.ID); err != nil || !reflect.DeepEqual(got, foreign) {
		t.Fatalf("other project pruned: %+v %v", got, err)
	}
	if again, err := groups.PruneGroups(ctx, f.main.Project, storage.GroupPruneOptions{}); err != nil || len(again) != 0 || again == nil {
		t.Fatalf("empty prune: %#v %v", again, err)
	}
}
