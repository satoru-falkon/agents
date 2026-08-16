package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type Decision struct {
	Finding     Finding
	Fingerprint string
	Action      string // "file" | "skip" | "regression"
	IssueNumber int
}

// Dedup classifies findings against the store's known findings and, for new
// candidates, asks the triage runner to catch near-duplicates of already
// open issues. Its second return value carries non-fatal warnings — e.g. a
// triage failure, which fails open (files the candidate as new rather than
// losing it) but is still worth surfacing to the run's warnings log.
func Dedup(ctx context.Context, st *store.Store, triage runner.Runner, triageModel string,
	runID int64, agent string, findings []Finding) ([]Decision, []string, error) {

	decisions := make([]Decision, 0, len(findings))
	var candidates []int // indexes into decisions that survive exact matching
	var warnings []string

	for _, f := range findings {
		fp := fingerprint.Compute(agent, f.Category, f.Files[0].Path, f.FingerprintHint)
		d := Decision{Finding: f, Fingerprint: fp}
		existing, err := st.GetFinding(fp)
		if err != nil {
			return nil, nil, err
		}
		switch {
		case existing == nil:
			d.Action = "file"
			candidates = append(candidates, len(decisions))
		case existing.Status == "fixed":
			d.Action = "regression"
			d.IssueNumber = existing.IssueNumber
			if err := st.TouchFinding(fp, runID); err != nil {
				return nil, nil, fmt.Errorf("dedup touch regression %s: %w", fp, err)
			}
		default: // filed, false_positive, duplicate, suppressed, pending_file
			d.Action = "skip"
			if err := st.TouchFinding(fp, runID); err != nil {
				return nil, nil, fmt.Errorf("dedup touch existing %s: %w", fp, err)
			}
		}
		decisions = append(decisions, d)
	}

	if len(candidates) == 0 {
		return decisions, warnings, nil
	}
	open, err := st.ListFindingsByStatus("filed")
	if err != nil {
		return nil, nil, err
	}
	if len(open) == 0 {
		return decisions, warnings, nil
	}

	dupOf, err := nearDuplicates(ctx, triage, triageModel, decisions, candidates, open)
	if err != nil {
		// Fail open: unable to triage, file as new to avoid losing findings.
		msg := fmt.Sprintf("triage dedup failed (filing candidates as new): %v", err)
		fmt.Fprintln(os.Stderr, msg)
		warnings = append(warnings, msg)
		return decisions, warnings, nil
	}
	for idx, issue := range dupOf {
		d := &decisions[idx]
		d.Action = "skip"
		d.IssueNumber = issue
		if err := st.InsertFinding(&store.Finding{Fingerprint: d.Fingerprint, Agent: agent,
			Category: d.Finding.Category, Title: d.Finding.Title, Severity: d.Finding.Severity,
			FilesJSON: mustJSON(d.Finding.Files), Evidence: d.Finding.Evidence,
			Recommendation: d.Finding.Recommendation}, runID); err != nil {
			return nil, nil, fmt.Errorf("dedup insert duplicate %s: %w", d.Fingerprint, err)
		}
		if err := st.SetFindingStatus(d.Fingerprint, "duplicate", "triage"); err != nil {
			return nil, nil, fmt.Errorf("dedup status duplicate %s: %w", d.Fingerprint, err)
		}
	}
	return decisions, warnings, nil
}

func nearDuplicates(ctx context.Context, triage runner.Runner, model string,
	decisions []Decision, candidates []int, open []store.Finding) (map[int]int, error) {

	var b strings.Builder
	b.WriteString("You deduplicate code-scan findings. Existing open issues:\n")
	for _, o := range open {
		fmt.Fprintf(&b, "- issue %d [%s/%s]: %s\n", o.IssueNumber, o.Agent, o.Category, o.Title)
	}
	b.WriteString("\nNew candidate findings:\n")
	for i, idx := range candidates {
		d := decisions[idx]
		fmt.Fprintf(&b, "- index %d [%s]: %s — %s\n", i, d.Finding.Category, d.Finding.Title, d.Finding.FingerprintHint)
	}
	b.WriteString(`
For each candidate decide if it describes the same underlying problem as an existing issue.
Answer between BEGIN_AGENTS_JSON and END_AGENTS_JSON as:
{"decisions": [{"index": 0, "duplicate_of_issue": 123} or {"index": 1, "new": true}, ...]}
`)
	res, err := triage.Run(ctx, runner.RunRequest{Prompt: b.String(), Model: model, Timeout: 5 * time.Minute})
	if err != nil {
		return nil, err
	}
	raw, err := runner.ExtractJSON(res.RawOutput)
	if err != nil {
		return nil, err
	}
	var out struct {
		Decisions []struct {
			Index            int  `json:"index"`
			DuplicateOfIssue int  `json:"duplicate_of_issue"`
			New              bool `json:"new"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	dup := map[int]int{}
	for _, d := range out.Decisions {
		if d.DuplicateOfIssue > 0 && d.Index >= 0 && d.Index < len(candidates) {
			dup[candidates[d.Index]] = d.DuplicateOfIssue
		}
	}
	return dup, nil
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
