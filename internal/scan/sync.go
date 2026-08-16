package scan

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

var fpComment = regexp.MustCompile(`<!-- agents-fingerprint: ([0-9a-zA-Z]+) -->`)

const watermarkKey = "github_sync_watermark"

func SyncVerdicts(ctx context.Context, gh *github.Client, st *store.Store, label string) error {
	var since time.Time
	if wm, err := st.KVGet(watermarkKey); err != nil {
		return err
	} else if wm != "" {
		since, _ = time.Parse(time.RFC3339, wm)
	}
	issues, err := gh.ListUpdatedIssues(ctx, label, since)
	if err != nil {
		return err
	}
	var maxUpdated time.Time
	for _, is := range issues {
		f, err := st.FindingByIssue(is.Number)
		if err != nil {
			return err
		}
		if f == nil {
			if m := fpComment.FindStringSubmatch(is.Body); m != nil {
				if f, err = st.GetFinding(m[1]); err != nil {
					return err
				}
			}
		}
		if f == nil {
			continue // human-filed issue under our label; not ours
		}
		switch {
		case is.State == "closed" && is.StateReason == "not_planned",
			slices.Contains(is.Labels, "false-positive"):
			if f.Status != "false_positive" {
				if err := st.SetFindingStatus(f.Fingerprint, "false_positive", "github"); err != nil {
					return err
				}
			}
		case is.State == "closed" && is.StateReason == "completed":
			if f.Status != "fixed" {
				if err := st.SetFindingStatus(f.Fingerprint, "fixed", "github"); err != nil {
					return err
				}
			}
		case is.State == "open" && (f.Status == "fixed" || f.Status == "false_positive"):
			if err := st.SetFindingStatus(f.Fingerprint, "filed", "github"); err != nil {
				return err
			}
		}
		if is.UpdatedAt.After(maxUpdated) {
			maxUpdated = is.UpdatedAt
		}
	}
	if !maxUpdated.IsZero() {
		return st.KVSet(watermarkKey, maxUpdated.UTC().Format(time.RFC3339))
	}
	return nil
}
