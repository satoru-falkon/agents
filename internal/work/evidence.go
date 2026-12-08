package work

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type evidenceReport struct {
	Criteria []CriterionEvidence `json:"criteria"`
}

// captureEvidence asks for a per-criterion verdict backed by something the run
// actually produced. The publish step must never turn a green wrapper line
// into evidence for a criterion that named a different command.
func (e *Engine) captureEvidence(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) {
	fallback := fallbackEvidence(cp)
	if len(cp.Validation) == 0 {
		cp.CriterionEvidence = fallback
		return
	}
	diff, _ := e.repo.DiffFrom(ctx, job.Worktree, cp.BaseSHA)
	if strings.TrimSpace(diff) == "" {
		diff, _ = e.repo.Diff(ctx, job.Worktree)
	}
	raw, err := e.askReadOnly(ctx, job.Worktree,
		evidencePrompt(issue, cp.AcceptanceCriteria, cp.Plan, cp.Validation, tail(diff, 30000)),
		e.modelsFor("review"))
	if err != nil {
		e.logf("#%d evidence capture failed; publishing explicit unverified markers: %v", issue.Number, err)
		cp.CriterionEvidence = fallback
		return
	}
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		e.logf("#%d evidence JSON missing: %v", issue.Number, err)
		cp.CriterionEvidence = fallback
		return
	}
	var report evidenceReport
	if err := json.Unmarshal(data, &report); err != nil {
		e.logf("#%d evidence JSON invalid: %v", issue.Number, err)
		cp.CriterionEvidence = fallback
		return
	}
	byID := map[string]CriterionEvidence{}
	for _, item := range report.Criteria {
		id := strings.ToUpper(strings.TrimSpace(item.ID))
		if !strings.HasPrefix(id, "AC") {
			continue
		}
		switch item.Status {
		case "verified", "partial", "unverified":
		default:
			item.Status = "unverified"
		}
		if strings.TrimSpace(item.Evidence) == "" {
			item.Status = "unverified"
			item.Evidence = "the evidence step returned no observation"
		}
		byID[id] = item
	}
	out := make([]CriterionEvidence, 0, len(cp.AcceptanceCriteria))
	for i, criterion := range cp.AcceptanceCriteria {
		id := fmt.Sprintf("AC%d", i+1)
		item, ok := byID[id]
		if !ok {
			item = CriterionEvidence{ID: id, Status: "unverified",
				Evidence: fmt.Sprintf("no evidence was captured for %q", criterion)}
		}
		item.ID = id
		out = append(out, item)
	}
	cp.CriterionEvidence = out
}

// fallbackEvidence never claims verification. It names the plan mapping so a
// reader can see what was intended, and marks it unverified.
func fallbackEvidence(cp *Checkpoint) []CriterionEvidence {
	out := make([]CriterionEvidence, 0, len(cp.AcceptanceCriteria))
	for i := range cp.AcceptanceCriteria {
		id := fmt.Sprintf("AC%d", i+1)
		status, evidence := "unverified", "no run-specific evidence was captured"
		if strings.Contains(strings.ToLower(cp.Plan), strings.ToLower(id)) {
			evidence = "the plan names " + id + ", but no run-specific evidence was captured"
		}
		out = append(out, CriterionEvidence{ID: id, Status: status, Evidence: evidence})
	}
	return out
}

func evidenceFor(cp *Checkpoint, index int) CriterionEvidence {
	id := fmt.Sprintf("AC%d", index+1)
	for _, item := range cp.CriterionEvidence {
		if strings.EqualFold(item.ID, id) {
			return item
		}
	}
	return CriterionEvidence{ID: id, Status: "unverified", Evidence: "no evidence was captured"}
}
