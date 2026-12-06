package work

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type TriageResult struct {
	Outcome            string   `json:"outcome"`
	Scope              string   `json:"scope"`
	AcceptanceCriteria []string `json:"acceptance_criteria"`
	Questions          []string `json:"questions"`
}

type reviewReport struct {
	Blocking    []Finding `json:"blocking"`
	Important   []Finding `json:"important"`
	Suggestions []Finding `json:"suggestions"`
}

func parseTriage(raw string) (*TriageResult, error) {
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out TriageResult
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("triage JSON: %w", err)
	}
	switch out.Outcome {
	case "ready", "needs_info", "split":
	default:
		return nil, fmt.Errorf("triage outcome must be ready|needs_info|split, got %q", out.Outcome)
	}
	if out.Outcome == "ready" && (strings.TrimSpace(out.Scope) == "" || len(out.AcceptanceCriteria) == 0) {
		return nil, fmt.Errorf("triage ready result needs a scope and at least one criterion")
	}
	return &out, nil
}

func parseReview(raw string) (*reviewReport, error) {
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	var out reviewReport
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("review JSON: %w", err)
	}
	return &out, nil
}

func (e *Engine) matching(phase, content string) []profile {
	var out []profile
	for _, p := range e.profiles {
		if !p.phases[phase] {
			continue
		}
		if len(p.when) == 0 {
			out = append(out, p)
			continue
		}
		for _, re := range p.when {
			if re.MatchString(content) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

func (e *Engine) triage(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	raw, err := e.askReadOnly(ctx, job.Worktree,
		triagePrompt(e.profiles[e.triageIndex], issue, e.repoContext(job.Worktree)), e.modelsFor("triage"))
	if err != nil {
		return err
	}
	res, err := parseTriage(raw)
	if err != nil {
		return err
	}
	if res.Outcome != "ready" {
		_ = e.gh.RemoveLabel(ctx, issue.Number, e.cfg.InProgressLabel)
		_ = e.gh.AddLabels(ctx, issue.Number, e.cfg.NeedsInfoLabel)
		_ = e.gh.Comment(ctx, issue.Number, needsInfoBody(res))
		_ = e.store.FinishJob(issue.Number, stateNeedsInfo, "triage needs human input")
		_ = e.store.AddJobEvent(issue.Number, stateNeedsInfo, res.Outcome)
		job.State = stateNeedsInfo
		return nil
	}
	cp.Scope = res.Scope
	cp.AcceptanceCriteria = res.AcceptanceCriteria
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, statePlanning, "triage ready")
}

func needsInfoBody(res *TriageResult) string {
	var b strings.Builder
	b.WriteString("## Agents needs more information\n\n")
	if res.Outcome == "split" {
		b.WriteString("This issue contains more than one independently deliverable outcome. Please split it or confirm the order.\n\n")
	} else {
		b.WriteString("Planning cannot start until these product decisions are made.\n\n")
	}
	if res.Scope != "" {
		b.WriteString("Proposed scope:\n\n" + res.Scope + "\n\n")
	}
	if len(res.AcceptanceCriteria) > 0 {
		b.WriteString("Proposed acceptance criteria:\n\n")
		for _, c := range res.AcceptanceCriteria {
			b.WriteString("- " + c + "\n")
		}
		b.WriteString("\n")
	}
	if len(res.Questions) > 0 {
		b.WriteString("Questions:\n\n")
		for _, q := range res.Questions {
			b.WriteString("- " + q + "\n")
		}
	}
	return b.String()
}

var planFilesRe = regexp.MustCompile(`(?m)^Files:\s*(.+)$`)

func planFileCount(plan string) int {
	paths := map[string]bool{}
	for _, match := range planFilesRe.FindAllStringSubmatch(plan, -1) {
		for _, path := range strings.Split(match[1], ",") {
			path = strings.Trim(strings.TrimSpace(path), "`")
			if path != "" {
				paths[path] = true
			}
		}
	}
	return len(paths)
}

func planIsComplex(plan string, criteria []string, cfg *config.EscalationConfig) bool {
	return len(plan) > cfg.PlanBytes || len(criteria) > cfg.Criteria || planFileCount(plan) > cfg.Files
}

func (e *Engine) plan(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	raw, err := e.askReadOnly(ctx, job.Worktree,
		planningPrompt(e.profiles[e.triageIndex], issue, cp.Scope, cp.AcceptanceCriteria, e.repoContext(job.Worktree)),
		e.modelsFor("planning"))
	if err != nil {
		return err
	}
	plan := strings.TrimSpace(raw)
	if len(plan) < 40 || !strings.Contains(plan, "### Task") {
		return fmt.Errorf("planning output is not a task plan")
	}
	if e.escalation != nil && e.escalation.Enabled && planIsComplex(plan, cp.AcceptanceCriteria, e.escalation) {
		escalated, err := e.askReadOnly(ctx, job.Worktree,
			planningPrompt(e.profiles[e.triageIndex], issue, cp.Scope, cp.AcceptanceCriteria, e.repoContext(job.Worktree))+
				"\n\nThis ticket exceeded the simple-plan budget. Produce a concise, complete plan with every task, file path, focused validation, and acceptance criterion.",
			withFallback(e.escalation.PlanningModel, e.modelFor("planning")))
		if err != nil {
			e.logf("#%d escalation plan failed, keeping the DeepSeek plan: %v", issue.Number, err)
		} else if trimmed := strings.TrimSpace(escalated); strings.Contains(trimmed, "### Task") {
			plan = trimmed
			cp.EscalatedModel = e.escalation.ReviewModel
		}
	}
	if len(plan) > e.planMaxBytes {
		condensed, err := e.askReadOnly(ctx, job.Worktree,
			condensePlanPrompt(plan, e.planMaxBytes), e.planningModels(cp))
		if err != nil {
			return err
		}
		plan = strings.TrimSpace(condensed)
		if len(plan) > e.planMaxBytes {
			return fmt.Errorf("planning output is %d bytes; maximum is %d", len(plan), e.planMaxBytes)
		}
	}
	cp.Plan = plan
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, stateReviewingPlan, "plan written")
}

func (e *Engine) reviewPlan(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	content := issue.Title + "\n" + issue.Body + "\n" + strings.Join(cp.AcceptanceCriteria, "\n") + "\n" + cp.Plan
	var feedback strings.Builder
	runReview := func(p profile, prompt string) error {
		raw, err := e.askReview(ctx, job.Worktree, prompt, e.reviewModels(cp))
		if err != nil {
			return err
		}
		rep, err := parseReview(raw)
		if err != nil {
			return err
		}
		cp.Reviews = append(cp.Reviews, Review{Agent: p.id, Blocking: rep.Blocking,
			Important: rep.Important, Suggestions: rep.Suggestions})
		for _, f := range append(rep.Blocking, rep.Important...) {
			fmt.Fprintf(&feedback, "- [%s] %s: %s %s\n", p.id, f.Summary, f.Details, f.Recommendation)
		}
		return nil
	}
	planReviewers := e.matching("plan_review", content)
	if n := e.cfg.PlanReviewProfiles; n > 0 && len(planReviewers) > n {
		planReviewers = planReviewers[:n]
	}
	for _, p := range planReviewers {
		if err := runReview(p, planReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan)); err != nil {
			return err
		}
	}
	for _, p := range e.matching("risk_review", content) {
		if err := runReview(p, riskReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan)); err != nil {
			return err
		}
	}
	if feedback.Len() > 0 {
		revised, err := e.askReadOnly(ctx, job.Worktree,
			planningPrompt(e.profiles[e.triageIndex], issue, cp.Scope, cp.AcceptanceCriteria, e.repoContext(job.Worktree))+
				"\n\nA review raised these findings. Revise the plan to address them:\n"+feedback.String(),
			e.planningModels(cp))
		if err != nil {
			return err
		}
		if strings.Contains(revised, "### Task") {
			cp.Plan = strings.TrimSpace(revised)
		}
	}
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, stateImplementing, "plan reviewed")
}

func (e *Engine) implement(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	raw, err := e.ask(ctx, job.Worktree, implementationPrompt(issue, cp.AcceptanceCriteria, cp.Plan), false,
		e.modelsFor("implementation"))
	if err != nil {
		return err
	}
	dirty, err := e.repo.Dirty(ctx, job.Worktree)
	if err != nil {
		return err
	}
	if !dirty {
		return fmt.Errorf("implementation made no changes%s", summarizeOutput(raw))
	}
	cp.ModelAttribution = append(cp.ModelAttribution, e.modelFor("implementation"))
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, stateValidating, "implementation written")
}

func (e *Engine) requireDirty(ctx context.Context, dir, step string) error {
	dirty, err := e.repo.Dirty(ctx, dir)
	if err != nil {
		return err
	}
	if !dirty {
		return fmt.Errorf("%s left the worktree unchanged; a model step probably discarded its own work", step)
	}
	return nil
}

func (e *Engine) validate(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	checks, failure := e.runValidation(ctx, job.Worktree)
	if failure != "" {
		if _, err := e.ask(ctx, job.Worktree,
			implementationRepairPrompt(issue, cp.AcceptanceCriteria, cp.Plan, failure), false,
			e.modelsFor("implementation")); err != nil {
			return err
		}
		if err := e.requireDirty(ctx, job.Worktree, "validation repair"); err != nil {
			return err
		}
		checks, failure = e.runValidation(ctx, job.Worktree)
	}
	cp.Validation = checks
	job.Checkpoint = mustJSON(cp)
	if failure != "" {
		return fmt.Errorf("validation failed after repair:\n%s", failure)
	}
	return e.transition(job, stateReviewingChange, "validation passed")
}

func (e *Engine) runValidation(ctx context.Context, dir string) ([]ValidationCheck, string) {
	var checks []ValidationCheck
	var failures []string
	for _, command := range e.cfg.ValidationCommands {
		out, err := runShell(ctx, dir, command, e.timeout)
		check := ValidationCheck{Command: command, Status: "passed", Evidence: tail(out, 4000)}
		if err != nil {
			check.Status = "failed"
			check.Evidence = tail(out+"\n"+err.Error(), 4000)
			failures = append(failures, fmt.Sprintf("$ %s\n%s", command, check.Evidence))
		}
		checks = append(checks, check)
	}
	return checks, strings.Join(failures, "\n\n")
}

func (e *Engine) reviewChange(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	if e.cfg.SkipChangeReview {
		job.Checkpoint = mustJSON(cp)
		return e.transition(job, statePublishing, "change review skipped by config")
	}
	diff, err := e.repo.Diff(ctx, job.Worktree)
	if err != nil {
		return err
	}
	if strings.TrimSpace(diff) == "" {
		return fmt.Errorf("no diff to review")
	}
	var validation strings.Builder
	for _, check := range cp.Validation {
		fmt.Fprintf(&validation, "- %s: %s\n", check.Command, check.Status)
	}
	reviewers := e.matching("plan_review", issue.Title+"\n"+issue.Body+"\n"+strings.Join(cp.AcceptanceCriteria, "\n"))
	if n := e.cfg.ChangeReviewProfiles; n > 0 && len(reviewers) > n {
		reviewers = reviewers[:n]
	}
	var feedback strings.Builder
	for _, p := range reviewers {
		raw, err := e.askReview(ctx, job.Worktree,
			changeReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan, tail(diff, 60000), validation.String()),
			e.reviewModels(cp))
		if err != nil {
			return err
		}
		rep, err := parseReview(raw)
		if err != nil {
			return err
		}
		cp.Reviews = append(cp.Reviews, Review{Agent: p.id, Blocking: rep.Blocking,
			Important: rep.Important, Suggestions: rep.Suggestions})
		for _, f := range append(rep.Blocking, rep.Important...) {
			fmt.Fprintf(&feedback, "- [%s] %s: %s %s\n", p.id, f.Summary, f.Details, f.Recommendation)
		}
	}
	if feedback.Len() > 0 {
		if _, err := e.ask(ctx, job.Worktree,
			implementationRepairPrompt(issue, cp.AcceptanceCriteria, cp.Plan, feedback.String()), false,
			e.modelsFor("implementation")); err != nil {
			return err
		}
		if err := e.requireDirty(ctx, job.Worktree, "review repair"); err != nil {
			return err
		}
		checks, failure := e.runValidation(ctx, job.Worktree)
		cp.Validation = checks
		if failure != "" {
			job.Checkpoint = mustJSON(cp)
			return fmt.Errorf("validation failed after review repair:\n%s", failure)
		}
	}
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, statePublishing, "change reviewed")
}

func (e *Engine) publish(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	dirty, err := e.repo.Dirty(ctx, job.Worktree)
	if err != nil {
		return err
	}
	head, err := e.repo.HeadSHA(ctx, job.Worktree)
	if err != nil {
		return err
	}
	sha := cp.CommitSHA
	if dirty {
		sha, err = e.repo.CommitAll(ctx, job.Worktree,
			fmt.Sprintf("feat: %s (#%d)", issue.Title, issue.Number),
			e.cfg.GitUserName, e.cfg.GitUserEmail)
		if err != nil {
			return err
		}
		cp.CommitSHA = sha
	} else if sha == "" && head == cp.BaseSHA {
		return fmt.Errorf("nothing to commit: the worktree has no changes (a model step probably reset it)")
	} else if sha == "" {
		sha = head
		cp.CommitSHA = sha
	}
	if err := e.repo.Push(ctx, job.Worktree, job.Branch); err != nil {
		return err
	}
	if len(cp.ModelAttribution) == 0 {
		cp.ModelAttribution = []string{e.modelFor("implementation")}
	}
	body := e.pullRequestBody(issue, cp, sha)
	_, url, err := e.gh.CreatePullRequest(ctx, fmt.Sprintf("%s (#%d)", issue.Title, issue.Number),
		job.Branch, e.cfg.BaseBranch, body, e.cfg.DraftPR)
	if err != nil {
		return err
	}
	job.PRURL = url
	job.Checkpoint = mustJSON(cp)
	if err := e.store.UpdateJob(job); err != nil {
		return err
	}
	_ = e.gh.Comment(ctx, issue.Number, fmt.Sprintf("Draft pull request: %s", url))
	_ = e.gh.RemoveLabel(ctx, issue.Number, e.cfg.InProgressLabel)
	if err := e.store.FinishJob(issue.Number, stateDone, ""); err != nil {
		return err
	}
	job.State = stateDone
	return e.store.AddJobEvent(issue.Number, stateDone, url)
}

func (e *Engine) pullRequestBody(issue github.Issue, cp *Checkpoint, sha string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Resolves #%d.\n\n", issue.Number)
	if cp.Scope != "" {
		b.WriteString("## Scope\n\n" + cp.Scope + "\n\n")
	}
	b.WriteString("## Acceptance criteria\n\n")
	for i, c := range cp.AcceptanceCriteria {
		fmt.Fprintf(&b, "- [ ] **AC%d** %s\n", i+1, c)
	}
	b.WriteString("\n## Validation\n\n")
	for _, check := range cp.Validation {
		fmt.Fprintf(&b, "- `%s` — **%s**\n", check.Command, check.Status)
	}
	b.WriteString("\n## Model attribution\n\n")
	seen := map[string]bool{}
	for _, model := range cp.ModelAttribution {
		if model != "" && !seen[model] {
			seen[model] = true
			fmt.Fprintf(&b, "- `%s`\n", model)
		}
	}
	fmt.Fprintf(&b, "\nCommit: `%s`\n\nGenerated by %s.\n", sha, e.cfg.Attribution)
	return b.String()
}

func (e *Engine) repoContext(dir string) string {
	var b strings.Builder
	b.WriteString("Repository entries (depth 2, capped):\n")
	count := 0
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || count >= 250 {
			return nil
		}
		rel, _ := filepath.Rel(dir, path)
		if rel == "." {
			return nil
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if len(parts) > 2 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch parts[0] {
		case ".git", "node_modules", "vendor", "dist", "build", "var", ".venv", "venv":
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		b.WriteString(rel + "\n")
		count++
		return nil
	})
	for _, name := range []string{"AGENTS.md", "README.md", "ARCHITECTURE.md", "CLAUDE.md"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		b.WriteString("\n<file path=\"" + name + "\">\n" + tail(string(raw), 6000) + "\n</file>\n")
	}
	return tail(b.String(), 28000)
}

func summarizeOutput(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	return ":\n" + tail(raw, 1000)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}
