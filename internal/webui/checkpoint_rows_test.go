package webui

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

func TestCheckpointRowStatusFollowsLifecycleAndReadiness(t *testing.T) {
	waiting := []storage.ReviewTarget{{Reason: "ready"}, {Reason: "target_incomplete"}}
	cases := []struct {
		name           string
		status         domain.PelletStatus
		ready, removed bool
		owner          string
		want           string
	}{
		{"ready", domain.PelletOpen, true, false, "", "Ready"},
		{"waiting", domain.PelletOpen, false, false, "", "Waiting for 1 pellet"},
		{"claimed", domain.PelletInProgress, true, false, "linked", "Reviewing"},
		{"claimed without name", domain.PelletInProgress, true, false, "", "Reviewing"},
		{"closed", domain.PelletClosed, true, false, "", "Reviewed"},
		{"removed", domain.PelletMaybeLater, true, true, "", "Removed"},
		{"deferred", domain.PelletMaybeLater, true, false, "", "Deferred"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := storage.Pellet{Status: tc.status, Checkpoint: &storage.ReviewCheckpoint{Ready: tc.ready, Removed: tc.removed, Targets: waiting}}
			label, help := checkpointRowStatus(p, tc.owner)
			if label != tc.want || help == "" {
				t.Fatalf("label=%q help=%q; want %q", label, help, tc.want)
			}
			if tc.owner != "" && !strings.Contains(help, tc.owner) {
				t.Fatalf("owner missing from help %q", help)
			}
		})
	}
}

func TestReviewQueueCountsAndHiddenScope(t *testing.T) {
	f, p, _, _ := workbenchFixture(t)
	ctx := context.Background()
	a := addWorkbenchPellet(t, f, p, "Selected open target", nil, domain.PelletOpen)
	b := addWorkbenchPellet(t, f, p, "Selected deferred target", nil, domain.PelletMaybeLater)
	cp, err := f.application.CreatePellet(ctx, p, storage.NewPellet{Title: "Only review", Kind: domain.PelletReviewCheckpoint, ReviewTargets: []domain.PelletReference{a.Reference, b.Reference}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(query string, active, ordinary, reviews int, members bool) string {
		t.Helper()
		r := performRequest(f.handler, http.MethodGet, "/projects/project1/tasks"+query, "", nil)
		s := r.Body.String()
		composition := fmt.Sprintf("%d pellets · %d reviews", ordinary, reviews)
		if ordinary == 1 {
			composition = strings.Replace(composition, "1 pellets", "1 pellet", 1)
		}
		if reviews == 1 {
			composition = strings.Replace(composition, "1 reviews", "1 review", 1)
		}
		for _, want := range []string{fmt.Sprintf("%d active in project", active), composition, fmt.Sprintf("reviews\">%d</small>", active)} {
			if r.Code != 200 || !strings.Contains(s, want) {
				t.Fatalf("%s: missing %q in response %d", query, want, r.Code)
			}
		}
		if members {
			for _, want := range []string{"Selected open target", "Selected deferred target", "Not shown by current filters", "Waiting for completion"} {
				if !strings.Contains(s, want) {
					t.Fatalf("scope lost %q", want)
				}
			}
		}
		return s
	}
	check("", 2, 1, 1, true)
	check("?status=all", 2, 2, 1, false)
	check("?q=Only+review", 2, 0, 1, true)
	check("?q=nothing-matches", 2, 0, 0, false)
	removed, err := f.application.RemoveCheckpoint(ctx, p, cp.Reference, storage.PelletVersion(cp))
	if err != nil {
		t.Fatal(err)
	}
	check("", 1, 1, 0, false)
	check("?status=all", 1, 2, 1, false)
	if s := check("?status=maybe_later", 1, 1, 1, true); !strings.Contains(s, `class="review-status">Removed`) {
		t.Fatal("removed review mislabeled")
	}
	if _, err = f.application.RestoreCheckpoint(ctx, p, removed.Reference, storage.PelletVersion(removed)); err != nil {
		t.Fatal(err)
	}
	check("", 2, 1, 1, true)
	if _, err = f.application.TransitionPellet(ctx, p, a.Reference, storage.PelletVersion(a), storage.PelletLifecycleRequest{Operation: storage.PelletClose}); err != nil {
		t.Fatal(err)
	}
	check("", 1, 0, 1, true) // checkpoint-only active queue
}

func TestCheckpointReadinessExplainsEachBlocker(t *testing.T) {
	for _, tc := range []struct {
		reasons []string
		ready   bool
		label   string
		phrases []string
	}{
		{[]string{"ready", "target_missing"}, true, "Ready", []string{"closed"}},
		{[]string{"target_incomplete"}, false, "Waiting for 1 pellet", []string{"1 selected pellet is closed"}},
		{[]string{"target_incomplete", "target_incomplete", "ready"}, false, "Waiting for 2 pellets", []string{"2 selected pellets are closed"}},
		{[]string{"unknown"}, false, "Review not ready", []string{"could not be confirmed"}},
	} {
		cp := &storage.ReviewCheckpoint{Ready: tc.ready}
		for _, reason := range tc.reasons {
			cp.Targets = append(cp.Targets, storage.ReviewTarget{Reason: reason})
		}
		got := checkpointReadiness(cp)
		if got.Label != tc.label {
			t.Fatalf("%v: %+v", tc.reasons, got)
		}
		for _, phrase := range tc.phrases {
			if !strings.Contains(got.Detail, phrase) {
				t.Errorf("%v: missing %q in %q", tc.reasons, phrase, got.Detail)
			}
		}
	}
}
