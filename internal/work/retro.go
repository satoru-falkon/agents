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

const defaultRetroInstructions = `You are the retrospective step of an issue worker. Evaluate one
completed or parked run and propose only improvements to the worker, its
prompts, its validation, or the repository, backed by evidence from this run.

Do not propose the ticket's own remaining implementation work, and do not
repeat findings that were already fixed in this run. Do not propose broad
rewrites, unrelated features, or speculative work. If the run was clean and
there is nothing actionable, return an empty issues list.`

type retroResult struct {
	Summary string       `json:"summary"`
	Issues  []retroIssue `json:"issues"`
}

type retroIssue struct {
	Title    string `json:"title"`
	Body     string `json:"body"`
	Severity string `json:"severity"`
	Evidence string `json:"evidence"`
}

func parseRetro(raw string) (*retroResult, error) {
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out retroResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("retrospective JSON: %w", err)
	}
	return &out, nil
}

// maybeRetrospect runs once per finished job, after the workflow has written
// its final state. It uses its own context so a cancelled ticket run does not
// drop the learning step.
func (e *Engine) maybeRetrospect(issue github.Issue) {
	if e.retro == nil {
		return
	}
	job, err := e.store.GetJob(issue.Number)
	if err != nil || job == nil {
		return
	}
	if job.State != stateDone && job.State != stateBlocked {
		return
	}
	cp := loadCheckpoint(job)
	if cp.Retrospective != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), e.retro.timeout)
	defer cancel()
	e.retrospect(ctx, issue, job, cp)
}

func (e *Engine) retrospect(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) {
	events, _ := e.store.ListJobEvents(issue.Number)
	prompt := e.retroPrompt(issue, job, cp, events)
	raw, err := e.askGuarded(ctx, job.Worktree, prompt, e.retro.timeout, e.modelsFor("retrospective"))
	if err != nil {
		e.logf("#%d retrospective failed: %v", issue.Number, err)
		return
	}
	result, err := parseRetro(raw)
	if err != nil {
		e.logf("#%d retrospective parse failed: %v", issue.Number, err)
		return
	}
	existing := map[string]bool{}
	if open, err := e.gh.ListOpenIssues(ctx, e.retro.label); err == nil {
		for _, found := range open {
			existing[strings.ToLower(strings.TrimSpace(found.Title))] = true
		}
	} else {
		e.logf("#%d retrospective dedupe lookup failed: %v", issue.Number, err)
	}
	var created []int
	for _, candidate := range result.Issues {
		if len(created) >= e.retro.maxIssues {
			break
		}
		title := strings.TrimSpace(candidate.Title)
		if title == "" || existing[strings.ToLower(title)] {
			continue
		}
		body := strings.TrimSpace(candidate.Body)
		if body == "" {
			body = candidate.Evidence
		}
		body = fmt.Sprintf("%s\n\n---\nFiled by the work agent retrospective after #%d (final state: `%s`).\nEvidence: %s\nModel: `%s`",
			body, issue.Number, job.State, strings.TrimSpace(candidate.Evidence), e.modelFor("retrospective"))
		number, err := e.gh.CreateIssue(ctx, title, body, []string{e.retro.label})
		if err != nil {
			e.logf("#%d retrospective could not file %q: %v", issue.Number, title, err)
			continue
		}
		existing[strings.ToLower(title)] = true
		created = append(created, number)
	}
	cp.Retrospective = strings.TrimSpace(result.Summary)
	if cp.Retrospective == "" {
		cp.Retrospective = "no actionable improvements"
	}
	cp.RetroIssues = created
	job.Checkpoint = mustJSON(cp)
	if err := e.store.UpdateJob(job); err != nil {
		e.logf("#%d retrospective could not save checkpoint: %v", issue.Number, err)
	}
	detail := cp.Retrospective
	if len(created) > 0 {
		detail = fmt.Sprintf("%s (filed %v)", detail, created)
	}
	_ = e.store.AddJobEvent(issue.Number, "retrospective", detail)
	if len(created) > 0 {
		_ = e.gh.Comment(ctx, issue.Number, fmt.Sprintf("Retrospective filed improvement issue(s): %s",
			joinInts(created)))
	}
}

func (e *Engine) retroPrompt(issue github.Issue, job *store.Job, cp *Checkpoint, events []store.JobEvent) string {
	var reviews strings.Builder
	for _, review := range cp.Reviews {
		fmt.Fprintf(&reviews, "- %s: %d blocking, %d important, %d suggestions\n",
			review.Agent, len(review.Blocking), len(review.Important), len(review.Suggestions))
		for _, finding := range append(review.Blocking, review.Important...) {
			fmt.Fprintf(&reviews, "  - %s\n", finding.Summary)
		}
	}
	var validation strings.Builder
	for _, check := range cp.Validation {
		fmt.Fprintf(&validation, "- `%s`: %s\n", check.Command, check.Status)
	}
	var timeline strings.Builder
	for _, event := range events {
		fmt.Fprintf(&timeline, "- %s %s: %s\n", event.CreatedAt, event.State, event.Detail)
	}
	return fmt.Sprintf(`%s

%s

<final_state>%s</final_state>
<error>%s</error>

<scope>
%s
</scope>

<acceptance_criteria>
%s
</acceptance_criteria>

<plan>
%s
</plan>

<validation>
%s
</validation>

<reviews>
%s
</reviews>

<timeline>
%s
</timeline>

At most %d improvement issues. Return JSON between the markers:
%s
{"summary":"one paragraph about how the worker behaved","issues":[{"title":"...","body":"...","severity":"low|medium|high","evidence":"specific observation from this run"}]}
%s

Each issue must be independently actionable and tied to this run. An empty
issues list is the correct answer when nothing needs improving.`,
		e.retro.instructions, issueBlock(issue), job.State, job.Error,
		tail(cp.Scope, 4000), criteriaBlock(cp.AcceptanceCriteria),
		tail(cp.Plan, 12000), validation.String(), reviews.String(), timeline.String(),
		e.retro.maxIssues, runner.JSONBegin, runner.JSONEnd)
}

func joinInts(values []int) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = fmt.Sprintf("#%d", value)
	}
	return strings.Join(parts, ", ")
}
