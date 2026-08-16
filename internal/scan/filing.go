package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

// IssueBody renders the GitHub issue body for a finding, including a
// fingerprint HTML comment used to correlate issue state back to the store.
// runID == 0 marks a retry-pass filing (the original run is gone by the time
// a retry happens), which gets its own attribution line instead of a run
// number.
func IssueBody(f Finding, fp, agent, runnerName, model string, runID int64) string {
	var b strings.Builder
	b.WriteString("### Evidence\n\n" + f.Evidence + "\n\n### Files\n\n")
	for _, fr := range f.Files {
		if fr.Line > 0 {
			fmt.Fprintf(&b, "- `%s` (line %d)\n", fr.Path, fr.Line)
		} else {
			fmt.Fprintf(&b, "- `%s`\n", fr.Path)
		}
	}
	b.WriteString("\n### Recommendation\n\n" + f.Recommendation + "\n\n---\n")
	if runID == 0 {
		fmt.Fprintf(&b, "Reported by agent `%s` (%s, model `%s`) in a retry pass.\n", agent, runnerName, model)
	} else {
		fmt.Fprintf(&b, "Reported by agent `%s` (%s, model `%s`) in run #%d.\n", agent, runnerName, model, runID)
	}
	fmt.Fprintf(&b, "Closing as *not planned* (or labeling `false-positive`) teaches the agent not to report this again.\n\n")
	fmt.Fprintf(&b, "<!-- agents-fingerprint: %s -->\n", fp)
	return b.String()
}

// FileDecisions applies dedup decisions: filing new issues, reopening
// regressions, and skipping duplicates/known findings. The first error
// encountered is returned, but processing continues for the remaining
// decisions so a single flaky call doesn't strand the rest of the run.
// Findings left in pending_file by an earlier failed filing attempt are not
// retried here — see RetryPendingFilings, which runs once per scan across
// all agents.
func FileDecisions(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string,
	agent, runnerName, model string, runID int64, decisions []Decision) error {

	var firstErr error
	record := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, d := range decisions {
		switch d.Action {
		case "file":
			if err := st.InsertFinding(&store.Finding{Fingerprint: d.Fingerprint, Agent: agent,
				Category: d.Finding.Category, Title: d.Finding.Title, Severity: d.Finding.Severity,
				FilesJSON: mustJSON(d.Finding.Files), Evidence: d.Finding.Evidence,
				Recommendation: d.Finding.Recommendation}, runID); err != nil {
				record(err)
				continue // no local row for this finding; never create an untracked GitHub issue
			}
			labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+d.Finding.Severity)
			if err := gh.EnsureLabels(ctx, labels); err != nil {
				record(err)
				continue // finding stays pending_file; retried next run
			}
			n, err := gh.CreateIssue(ctx, d.Finding.Title,
				IssueBody(d.Finding, d.Fingerprint, agent, runnerName, model, runID), labels)
			if err != nil {
				record(err)
				continue
			}
			record(st.SetFindingIssue(d.Fingerprint, n))
		case "regression":
			if err := gh.Reopen(ctx, d.IssueNumber); err != nil {
				labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+d.Finding.Severity)
				n, cErr := gh.CreateIssue(ctx, "Regression of #"+fmt.Sprint(d.IssueNumber)+": "+d.Finding.Title,
					IssueBody(d.Finding, d.Fingerprint, agent, runnerName, model, runID), labels)
				if cErr != nil {
					record(cErr)
					continue
				}
				record(st.SetFindingIssue(d.Fingerprint, n))
			} else {
				record(st.SetFindingStatus(d.Fingerprint, "filed", "engine"))
			}
		case "skip":
			// nothing to do
		}
	}
	return firstErr
}

// RetryPendingFilings files every finding across every agent still stuck in
// pending_file status from an earlier failed filing attempt. It runs once
// per scan (after all agents' FileDecisions calls), not per agent, since a
// pending finding's original agent-scoped run is long over by retry time.
// Each retry's issue body is attributed via IssueBody's runID == 0 form
// ("in a retry pass") with runnerName "retry" and model "previous", since the
// finding's original runner/model aren't retained in the store. The first
// error encountered is returned, but processing continues for the remaining
// findings so a single flaky call doesn't strand the rest.
func RetryPendingFilings(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string) error {
	pending, err := st.ListFindingsByStatus("pending_file")
	if err != nil {
		return err
	}
	var firstErr error
	for _, p := range pending {
		if p.IssueNumber != 0 {
			continue
		}
		var files []FileRef
		_ = json.Unmarshal([]byte(p.FilesJSON), &files) // best-effort; proceed with empty Files on failure
		f := Finding{Title: p.Title, Severity: p.Severity, Category: p.Category,
			Files: files, Evidence: p.Evidence, Recommendation: p.Recommendation}
		labels := append(append([]string{}, baseLabels...), "agent:"+p.Agent, "severity:"+p.Severity)
		if err := gh.EnsureLabels(ctx, labels); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		n, err := gh.CreateIssue(ctx, p.Title, IssueBody(f, p.Fingerprint, p.Agent, "retry", "previous", 0), labels)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if err := st.SetFindingIssue(p.Fingerprint, n); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
