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
	fmt.Fprintf(&b, "Reported by agent `%s` (%s, model `%s`) in run #%d.\n", agent, runnerName, model, runID)
	fmt.Fprintf(&b, "Closing as *not planned* (or labeling `false-positive`) teaches the agent not to report this again.\n\n")
	fmt.Fprintf(&b, "<!-- agents-fingerprint: %s -->\n", fp)
	return b.String()
}

// FileDecisions applies dedup decisions: filing new issues, reopening
// regressions, and skipping duplicates/known findings. It also retries any
// findings for this agent left in pending_file status by an earlier failed
// filing attempt. The first error encountered is returned, but processing
// continues for the remaining decisions/findings so a single flaky call
// doesn't strand the rest of the run.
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
	// Retry findings stuck in pending_file from earlier failed filings.
	pending, err := st.ListFindingsByStatus("pending_file")
	record(err)
	for _, p := range pending {
		if p.Agent != agent || p.IssueNumber != 0 {
			continue
		}
		var alreadyHandled bool
		for _, d := range decisions {
			if d.Fingerprint == p.Fingerprint {
				alreadyHandled = true
				break
			}
		}
		if alreadyHandled {
			continue
		}
		labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+p.Severity)
		if err := gh.EnsureLabels(ctx, labels); err != nil {
			record(err)
			continue
		}
		// The original run's runner/model are gone by retry time; attribute the
		// filing to the current run doing the work, which is the honest record.
		var files []FileRef
		_ = json.Unmarshal([]byte(p.FilesJSON), &files) // best-effort; proceed with empty Files on failure
		rf := Finding{Title: p.Title, Severity: p.Severity, Category: p.Category,
			Files: files, Evidence: p.Evidence, Recommendation: p.Recommendation}
		n, err := gh.CreateIssue(ctx, p.Title,
			IssueBody(rf, p.Fingerprint, agent, runnerName, model, runID), labels)
		if err != nil {
			record(err)
			continue
		}
		record(st.SetFindingIssue(p.Fingerprint, n))
	}
	return firstErr
}
