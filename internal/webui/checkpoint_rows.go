package webui

import (
	"fmt"
	"net/url"

	"pellets/internal/domain"
	"pellets/internal/storage"
)

type checkpointTargetView struct {
	Reference, Title, URL, Status, Reason string
	Hidden                                bool
}

func checkpointTargetReason(target storage.ReviewTarget) string {
	switch target.Reason {
	case "ready":
		return "Closed"
	case "target_missing":
		return "Closed and purged; selected scope retained"
	case "target_incomplete":
		return "Waiting for completion"
	default:
		return "Readiness unavailable"
	}
}

type checkpointReadinessView struct {
	Label, Detail string
}

// A checkpoint is ready once every selected pellet is closed. Purged targets
// were closed before removal, so they never block a review.
func checkpointReadiness(checkpoint *storage.ReviewCheckpoint) checkpointReadinessView {
	if checkpoint.Ready {
		return checkpointReadinessView{Label: "Ready", Detail: "Every selected pellet is closed. An agent can claim this review."}
	}
	waiting := 0
	for _, target := range checkpoint.Targets {
		if target.Reason == "target_incomplete" {
			waiting++
		}
	}
	if waiting == 0 {
		return checkpointReadinessView{Label: "Review not ready", Detail: "Inspect the selected targets; their readiness could not be confirmed."}
	}
	noun, verb := "pellets", "are"
	if waiting == 1 {
		noun, verb = "pellet", "is"
	}
	return checkpointReadinessView{
		Label:  fmt.Sprintf("Waiting for %d %s", waiting, noun),
		Detail: fmt.Sprintf("The review can start after %d selected %s %s closed.", waiting, noun, verb),
	}
}

func (p pelletView) ScopeEditURL() string {
	u, _ := url.Parse(p.URL)
	q := u.Query()
	q.Set("edit_scope", "1")
	u.RawQuery = q.Encode()
	return u.String()
}

func (h *handler) prepareCheckpointRows(data *pageData) {
	for i := range data.Pellets {
		p := &data.Pellets[i]
		if p.Pellet.Checkpoint == nil {
			continue
		}
		p.CSRF = data.CSRF
		p.ReviewStatus, p.ReviewHelp = checkpointRowStatus(p.Pellet, p.OwnerName)
	}
}

func checkpointRowStatus(p storage.Pellet, owner string) (string, string) {
	if p.Checkpoint.Removed {
		return "Removed", "Deferred by removal. Restore this review from its actions menu."
	}
	switch p.Status {
	case domain.PelletMaybeLater:
		return "Deferred", "This review is outside the active queue."
	case domain.PelletClosed:
		return "Reviewed", "This review is closed. Follow-up pellets, if any, are in the queue."
	case domain.PelletInProgress:
		if owner != "" {
			return "Reviewing", "Claimed by " + owner + "."
		}
		return "Reviewing", "Claimed by a workspace."
	}
	readiness := checkpointReadiness(p.Checkpoint)
	return readiness.Label, readiness.Detail
}
