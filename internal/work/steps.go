package work

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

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
var planTaskRe = regexp.MustCompile(`(?m)^###\s+Task\s+T\d+`)
var planValidationRe = regexp.MustCompile(`(?mi)^\s*Focused validation:\s*(.+)$`)

// planValidationCommands extracts the plan's per-task focused commands so the
// validating state can run and record them. Narrowed gate runs, mutant sweeps,
// installs and placeholder commands are skipped: the deployment validator
// already runs the repository gate on the shipped tree.
func planValidationCommands(plan string) []string {
	seen := map[string]bool{}
	var out []string
	for _, command := range allPlanValidationLines(plan) {
		lower := strings.ToLower(command)
		if seen[command] || len(out) >= 8 {
			continue
		}
		if strings.Contains(lower, "local-gates.sh") ||
			strings.Contains(lower, "work-validation") ||
			strings.Contains(lower, "validate-worktree") ||
			strings.Contains(lower, "mutants") ||
			strings.Contains(lower, "contador-e2e") ||
			strings.Contains(lower, "playwright") ||
			strings.Contains(lower, "pnpm install") ||
			strings.Contains(lower, "npm install") ||
			strings.Contains(lower, "uv sync") ||
			strings.HasPrefix(lower, "git ") {
			continue
		}
		seen[command] = true
		out = append(out, command)
	}
	return out
}

// allPlanValidationLines returns every distinct Focused validation command,
// including the expensive ones the worker intentionally leaves to the
// deployment validator. The PR lists them with their run/not-run status.
func allPlanValidationLines(plan string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range planValidationRe.FindAllStringSubmatch(plan, -1) {
		command := strings.Trim(strings.TrimSpace(match[1]), "`")
		command = strings.TrimSpace(strings.TrimPrefix(command, "$"))
		if command == "" || seen[command] || strings.Contains(command, "...") || strings.Contains(command, "<") {
			continue
		}
		seen[command] = true
		out = append(out, command)
	}
	return out
}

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

func planFiles(plan string) []string {
	seen := map[string]bool{}
	var out []string
	for _, match := range planFilesRe.FindAllStringSubmatch(plan, -1) {
		for _, path := range strings.Split(match[1], ",") {
			path = strings.Trim(strings.TrimSpace(path), "`")
			if path != "" && !seen[path] {
				seen[path] = true
				out = append(out, path)
			}
		}
	}
	return out
}

func planTaskCount(plan string) int { return len(planTaskRe.FindAllStringIndex(plan, -1)) }

// pastedCodeLines counts lines inside fenced code blocks. A plan cites
// file:line; pasting whole classes makes it unreviewable and is what produced
// the 171 KB plans this contract exists to stop.
func pastedCodeLines(plan string) int {
	inside, total := false, 0
	for _, line := range strings.Split(plan, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inside = !inside
			continue
		}
		if inside {
			total++
		}
	}
	return total
}

// planContractError rejects a plan before it reaches reviewers. It is
// deliberately mechanical: size, task count, AC coverage, and pasted code.
func (e *Engine) planContractError(plan string, criteria []string) error {
	if len(plan) > e.planMaxBytes {
		return fmt.Errorf("plan is %d bytes; maximum is %d", len(plan), e.planMaxBytes)
	}
	lines := strings.Count(plan, "\n") + 1
	if e.planMaxLines > 0 && lines > e.planMaxLines {
		return fmt.Errorf("plan is %d lines; maximum is %d", lines, e.planMaxLines)
	}
	tasks := planTaskCount(plan)
	if tasks == 0 {
		return fmt.Errorf("plan has no '### Task Tn:' sections")
	}
	if tasks > 8 {
		return fmt.Errorf("plan has %d tasks; maximum is 8", tasks)
	}
	if code := pastedCodeLines(plan); code > 40 {
		return fmt.Errorf("plan pastes %d lines of code; cite file:line instead", code)
	}
	lower := strings.ToLower(plan)
	for i := range criteria {
		id := fmt.Sprintf("ac%d", i+1)
		if !strings.Contains(lower, id) {
			return fmt.Errorf("plan does not map %s to a task", strings.ToUpper(id))
		}
	}
	return nil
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
			e.logf("#%d escalation plan failed, keeping the fast-model plan: %v", issue.Number, err)
		} else if trimmed := strings.TrimSpace(escalated); strings.Contains(trimmed, "### Task") {
			plan = trimmed
			cp.EscalatedModel = e.escalation.ReviewModel
		}
	}
	// Validate the 120-line/8-task contract before checkpointing anything.
	for attempt := 0; ; attempt++ {
		contractErr := e.planContractError(plan, cp.AcceptanceCriteria)
		if contractErr == nil {
			break
		}
		if attempt >= 1 {
			return fmt.Errorf("plan rejected: %w", contractErr)
		}
		e.logf("#%d plan rejected (%v); asking once for a condensed plan", issue.Number, contractErr)
		condensed, err := e.askReadOnly(ctx, job.Worktree,
			condensePlanPrompt(plan, e.planMaxBytes)+
				fmt.Sprintf("\n\nThe previous plan also failed this check: %s", contractErr),
			e.planningModels(cp))
		if err != nil {
			return err
		}
		plan = strings.TrimSpace(condensed)
	}
	cp.Plan = plan
	job.Checkpoint = mustJSON(cp)
	return e.transition(job, stateReviewingPlan, "plan written")
}

func (e *Engine) reviewPlan(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	content := issue.Title + "\n" + issue.Body + "\n" + strings.Join(cp.AcceptanceCriteria, "\n") + "\n" + cp.Plan
	var feedback strings.Builder
	var findings []string
	runReview := func(p profile, phase, prompt string) error {
		raw, err := e.askReview(ctx, job.Worktree, prompt, e.reviewModels(cp))
		if err != nil {
			return err
		}
		rep, err := parseReview(raw)
		if err != nil {
			return err
		}
		review := Review{Agent: p.id, Phase: phase, Blocking: rep.Blocking,
			Important: rep.Important, Suggestions: rep.Suggestions}
		if len(rep.Blocking)+len(rep.Important) == 0 {
			review.Disposition = "no blocking/important findings"
		} else {
			review.Disposition = "sent back to planning"
		}
		cp.Reviews = append(cp.Reviews, review)
		// Persist each reviewer's output before starting the next one. A killed
		// review must leave the findings it already produced.
		job.Checkpoint = mustJSON(cp)
		if err := e.store.UpdateJob(job); err != nil {
			return err
		}
		for _, f := range append(rep.Blocking, rep.Important...) {
			fmt.Fprintf(&feedback, "- [%s] %s: %s %s\n", p.id, f.Summary, f.Details, f.Recommendation)
			findings = append(findings, fmt.Sprintf("- [%s] %s — pending change-review verification", p.id, f.Summary))
		}
		return nil
	}
	planReviewers := e.matching("plan_review", content)
	if n := e.cfg.PlanReviewProfiles; n > 0 && len(planReviewers) > n {
		planReviewers = planReviewers[:n]
	}
	for _, p := range planReviewers {
		if err := runReview(p, "plan", planReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan)); err != nil {
			return err
		}
	}
	for _, p := range e.matching("risk_review", content) {
		if err := runReview(p, "risk", riskReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan)); err != nil {
			return err
		}
	}
	if feedback.Len() > 0 {
		revised, err := e.askReadOnly(ctx, job.Worktree,
			planningPrompt(e.profiles[e.triageIndex], issue, cp.Scope, cp.AcceptanceCriteria, e.repoContext(job.Worktree))+
				"\n\nA review raised these findings. Revise the plan to address them. End the plan with a section titled '## Review dispositions' listing every finding and how the revised tasks address it:\n"+feedback.String(),
			e.planningModels(cp))
		if err != nil {
			return err
		}
		if strings.Contains(revised, "### Task") {
			cp.Plan = strings.TrimSpace(revised)
			if !strings.Contains(strings.ToLower(cp.Plan), "review dispositions") {
				cp.Plan += "\n\n## Review dispositions\n" + strings.Join(findings, "\n") + "\n"
			}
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
	// Commit the implementation before the long validation phase starts. A
	// killed validation then leaves a branch commit, not a dirty worktree.
	if sha := e.checkpointCommit(ctx, job, "implementation"); sha != "" {
		cp.CommitSHA = sha
		job.Checkpoint = mustJSON(cp)
	}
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
	cp.Validation = nil
	checks, failure := e.runValidation(ctx, job, cp)
	if failure != "" {
		if _, err := e.ask(ctx, job.Worktree,
			implementationRepairPrompt(issue, cp.AcceptanceCriteria, cp.Plan, failure), false,
			e.modelsFor("implementation")); err != nil {
			return err
		}
		if err := e.requireDirty(ctx, job.Worktree, "validation repair"); err != nil {
			return err
		}
		e.checkpointCommit(ctx, job, "validation repair")
		cp.Validation = nil
		checks, failure = e.runValidation(ctx, job, cp)
	}
	cp.Validation = checks
	job.Checkpoint = mustJSON(cp)
	if failure != "" {
		return fmt.Errorf("validation failed after repair:\n%s", failure)
	}
	// The validator may have rebased onto a newer main; use the actual merge
	// base so evidence and the scope check describe this branch only.
	if base, err := e.repo.MergeBase(ctx, job.Worktree, "origin/"+e.cfg.BaseBranch); err == nil && base != "" {
		cp.BaseSHA = base
	}
	e.captureEvidence(ctx, issue, job, cp)
	job.Checkpoint = mustJSON(cp)
	if err := e.store.UpdateJob(job); err != nil {
		return err
	}
	return e.transition(job, stateReviewingChange, "validation passed")
}

// runValidation runs the deployment's commands under one overall phase
// deadline, persisting each result as it completes. A command may not consume
// the whole phase: the deadline bounds the phase, not each command.
func (e *Engine) runValidation(ctx context.Context, job *store.Job, cp *Checkpoint) ([]ValidationCheck, string) {
	var checks []ValidationCheck
	var failures []string
	deadline := time.Now().Add(e.validationTimeout)
	vctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	commands := append([]string{}, e.cfg.ValidationCommands...)
	if e.runPlanValidation {
		for _, command := range planValidationCommands(cp.Plan) {
			duplicate := false
			for _, existing := range commands {
				if existing == command {
					duplicate = true
					break
				}
			}
			if !duplicate {
				commands = append(commands, command)
			}
		}
	}
	for _, command := range commands {
		if vctx.Err() != nil {
			failures = append(failures, fmt.Sprintf(
				"validation phase exceeded %s before running `%s`", e.validationTimeout, command))
			break
		}
		started := time.Now()
		out, err := runShell(vctx, job.Worktree, command, e.validationTimeout)
		check := ValidationCheck{
			Command:    command,
			Status:     "passed",
			Evidence:   tail(out, 4000),
			DurationMS: time.Since(started).Milliseconds(),
		}
		if err != nil {
			check.Status = "failed"
			check.Evidence = tail(out+"\n"+err.Error(), 4000)
			failures = append(failures, fmt.Sprintf("$ %s\n%s", command, check.Evidence))
		}
		checks = append(checks, check)
		cp.Validation = append(cp.Validation, check)
		job.Checkpoint = mustJSON(cp)
		if saveErr := e.store.UpdateJob(job); saveErr != nil {
			e.logf("#%d could not persist validation checkpoint: %v", job.IssueNumber, saveErr)
		}
	}
	return checks, strings.Join(failures, "\n\n")
}

func (e *Engine) reviewChange(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) error {
	if e.cfg.SkipChangeReview && !e.mustReviewChange(ctx, issue, job, cp) {
		cp.ReviewSkipped = "change review skipped by config"
		job.Checkpoint = mustJSON(cp)
		return e.transition(job, statePublishing, cp.ReviewSkipped)
	}
	diff, err := e.repo.DiffFrom(ctx, job.Worktree, cp.BaseSHA)
	if err != nil {
		return err
	}
	if strings.TrimSpace(diff) == "" {
		// The implementation may still be uncommitted after an operator resume.
		diff, err = e.repo.Diff(ctx, job.Worktree)
		if err != nil {
			return err
		}
	}
	if strings.TrimSpace(diff) == "" {
		return fmt.Errorf("no diff to review")
	}
	var validation strings.Builder
	for _, check := range cp.Validation {
		fmt.Fprintf(&validation, "- %s: %s — %s\n", check.Command, check.Status, firstLine(check.Evidence))
	}
	reviewers := e.matching("plan_review", issue.Title+"\n"+issue.Body+"\n"+strings.Join(cp.AcceptanceCriteria, "\n"))
	if n := e.cfg.ChangeReviewProfiles; n > 0 && len(reviewers) > n {
		reviewers = reviewers[:n]
	}
	if len(reviewers) == 0 {
		// A deployment with no plan-review profile still gets one independent
		// check of the final diff; otherwise `done` would mean "nobody looked".
		reviewers = []profile{e.profiles[e.triageIndex]}
	}
	var feedback strings.Builder
	for _, p := range reviewers {
		raw, err := e.askReviewTimed(ctx, job.Worktree,
			changeReviewPrompt(p, issue, cp.AcceptanceCriteria, cp.Plan, tail(diff, 60000), validation.String()),
			e.reviewTimeoutFor(cp), e.reviewModels(cp))
		if err != nil {
			return err
		}
		rep, err := parseReview(raw)
		if err != nil {
			return err
		}
		review := Review{Agent: p.id, Phase: "change", Blocking: rep.Blocking,
			Important: rep.Important, Suggestions: rep.Suggestions}
		if len(rep.Blocking)+len(rep.Important) == 0 {
			review.Disposition = "passed"
		} else {
			review.Disposition = "repaired and revalidated"
		}
		cp.Reviews = append(cp.Reviews, review)
		// Persist each reviewer's verdict before the next one starts.
		job.Checkpoint = mustJSON(cp)
		if err := e.store.UpdateJob(job); err != nil {
			return err
		}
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
		e.checkpointCommit(ctx, job, "review repair")
		cp.Validation = nil
		checks, failure := e.runValidation(ctx, job, cp)
		cp.Validation = checks
		if failure != "" {
			job.Checkpoint = mustJSON(cp)
			return fmt.Errorf("validation failed after review repair:\n%s", failure)
		}
		e.captureEvidence(ctx, issue, job, cp)
	}
	job.Checkpoint = mustJSON(cp)
	if err := e.store.UpdateJob(job); err != nil {
		return err
	}
	return e.transition(job, statePublishing, "change reviewed")
}

// mustReviewChange protects the cases where a config-level throughput
// trade-off would ship unreviewed work: a security/severity label, any
// blocking finding from a plan review, or a review-only artifact (a decision
// record or spec) where the document itself is the product.
func (e *Engine) mustReviewChange(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) bool {
	for _, label := range issue.Labels {
		lower := strings.ToLower(label)
		for _, forced := range e.cfg.ForceReviewLabels {
			if lower == strings.ToLower(forced) {
				return true
			}
		}
		if strings.Contains(lower, "security") ||
			strings.Contains(lower, "severity:high") || strings.Contains(lower, "severity:critical") {
			return true
		}
	}
	for _, review := range cp.Reviews {
		if len(review.Blocking) > 0 {
			return true
		}
	}
	if changed, err := e.repo.ChangedSince(ctx, job.Worktree, cp.BaseSHA); err == nil {
		for _, path := range changed {
			if strings.HasPrefix(path, "docs/decisions/") || strings.HasPrefix(path, "docs/superpowers/") {
				return true
			}
		}
	}
	return false
}

// reviewTimeoutFor sizes the review to the plan's validation surface instead
// of using one fixed ten-minute cap for every ticket. Reviewers that reconcile
// several criteria need more time; a small ticket should not inherit a huge
// budget.
func (e *Engine) reviewTimeoutFor(cp *Checkpoint) time.Duration {
	base := e.reviewTimeout
	extra := time.Duration(planTaskCount(cp.Plan)) * 2 * time.Minute
	if extra > 25*time.Minute {
		extra = 25 * time.Minute
	}
	return base + extra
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
	} else if sha == "" || sha != head {
		// A rebase or an external commit moved HEAD after the last checkpoint.
		sha = head
		cp.CommitSHA = sha
	}
	// The receipt and the PR must describe the same commit, so finish checks
	// run after the final commit exists.
	if err := e.finishCheck(ctx, job, cp, sha); err != nil {
		job.Checkpoint = mustJSON(cp)
		return err
	}
	cp.ScopeChanges = e.scopeChanges(ctx, job, cp)
	e.fileFollowUps(ctx, issue, job, cp)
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

// finishCheck makes `done` mean the run's own evidence exists. A green
// validation command is not enough when the deployment opted into a gate
// receipt, and a run with no review at all must not publish silently.
func (e *Engine) finishCheck(ctx context.Context, job *store.Job, cp *Checkpoint, sha string) error {
	if len(cp.Validation) == 0 {
		return fmt.Errorf("refusing to publish: validation recorded no commands")
	}
	for _, check := range cp.Validation {
		if check.Status != "passed" {
			return fmt.Errorf("refusing to publish: validation `%s` is %s", check.Command, check.Status)
		}
	}
	if cp.ReviewSkipped == "" && len(cp.Reviews) == 0 {
		return fmt.Errorf("refusing to publish: no change review was recorded")
	}
	if e.cfg.RequireGateReceipt {
		receipt, err := e.readGateReceipt(ctx, job.Worktree, sha)
		if err != nil {
			if evidenceSaysNoGates(cp.Validation) {
				cp.GateReceipt = "No gate selected for this diff (docs-only or equivalent); whitespace check only."
			} else {
				return err
			}
		} else {
			cp.GateReceipt = receipt
		}
	}
	return nil
}

func evidenceSaysNoGates(checks []ValidationCheck) bool {
	for _, check := range checks {
		if strings.Contains(strings.ToLower(check.Evidence), "no gate selected") {
			return true
		}
	}
	return false
}

func (e *Engine) readGateReceipt(ctx context.Context, dir, sha string) (string, error) {
	out, err := runShell(ctx, dir, "git rev-parse --path-format=absolute --git-dir", time.Minute)
	if err != nil {
		return "", fmt.Errorf("refusing to publish: cannot locate the git dir: %w", err)
	}
	gitDir := strings.TrimSpace(out)
	path := filepath.Join(gitDir, "local-gates", "receipt-"+sha)
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("refusing to publish: required gate receipt for %s is missing (%s)", sha, path)
	}
	return string(raw), nil
}

// scopeChanges records files the implementation touched outside the plan's
// declared list instead of repeating the narrow scope in the PR as if nothing
// had grown.
func (e *Engine) scopeChanges(ctx context.Context, job *store.Job, cp *Checkpoint) []string {
	planned := planFiles(cp.Plan)
	if len(planned) == 0 {
		return nil
	}
	changed, err := e.repo.ChangedSince(ctx, job.Worktree, cp.BaseSHA)
	if err != nil {
		e.logf("#%d could not list changed files: %v", job.IssueNumber, err)
		return nil
	}
	var out []string
	for _, path := range changed {
		if !matchesPlanned(path, planned) {
			out = append(out, path)
		}
	}
	return out
}

func matchesPlanned(path string, planned []string) bool {
	for _, p := range planned {
		p = strings.TrimSuffix(strings.TrimSpace(p), "/")
		if path == p || strings.HasPrefix(path, p+"/") || strings.HasPrefix(p, path+"/") {
			return true
		}
	}
	return false
}

// fileFollowUps opens one issue per deferred review suggestion when the
// deployment enables it, and records their numbers on the checkpoint. Without
// it the PR body is still the durable list.
func (e *Engine) fileFollowUps(ctx context.Context, issue github.Issue, job *store.Job, cp *Checkpoint) {
	f := e.cfg.FollowUps
	if f == nil || !f.Enabled {
		return
	}
	existing := map[string]bool{}
	if open, err := e.gh.ListOpenIssues(ctx, f.Label); err == nil {
		for _, found := range open {
			existing[strings.ToLower(strings.TrimSpace(found.Title))] = true
		}
	}
	created := 0
	for _, review := range cp.Reviews {
		for _, finding := range review.Suggestions {
			if created >= f.Max {
				return
			}
			title := fmt.Sprintf("Follow-up from #%d (%s): %s", issue.Number, review.Agent, finding.Summary)
			if existing[strings.ToLower(strings.TrimSpace(title))] {
				continue
			}
			body := fmt.Sprintf("%s\n\n**Location:** %s\n\n**Recommendation:** %s\n\nDeferred by #%d.\n\nFiled by the work agent.",
				finding.Details, finding.Location, finding.Recommendation, issue.Number)
			number, err := e.gh.CreateIssue(ctx, title, body, []string{f.Label})
			if err != nil {
				e.logf("#%d could not file follow-up %q: %v", issue.Number, title, err)
				continue
			}
			existing[strings.ToLower(title)] = true
			cp.FollowUpIssues = append(cp.FollowUpIssues, number)
			created++
		}
	}
}

func (e *Engine) pullRequestBody(issue github.Issue, cp *Checkpoint, sha string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Resolves #%d.\n\n", issue.Number)
	if cp.Scope != "" {
		b.WriteString("## Scope\n\n" + cp.Scope + "\n\n")
	}
	b.WriteString("## Acceptance criteria\n\n")
	for i, criterion := range cp.AcceptanceCriteria {
		ev := evidenceFor(cp, i)
		marker := "[ ]"
		if ev.Status == "verified" || ev.Status == "partial" {
			marker = "[x]"
		}
		fmt.Fprintf(&b, "- %s **AC%d** %s — ", marker, i+1, criterion)
		if ev.Status == "verified" {
			b.WriteString(ev.Evidence)
		} else if ev.Status == "partial" {
			b.WriteString("**partial**: " + ev.Evidence)
		} else {
			b.WriteString("**not verified**: " + ev.Evidence)
		}
		b.WriteString("\n")
	}
	b.WriteString("\n## Validation\n\n")
	b.WriteString("| Command | Result | Time | Evidence |\n|---|---|---|---|\n")
	for _, check := range cp.Validation {
		fmt.Fprintf(&b, "| `%s` | **%s** | %.1fs | %s |\n",
			escapeCell(check.Command), check.Status,
			float64(check.DurationMS)/1000, escapeCell(firstLine(check.Evidence)))
	}
	if lines := allPlanValidationLines(cp.Plan); len(lines) > 0 {
		b.WriteString("\n### Plan-named commands\n\n")
		for _, command := range lines {
			status := "not run by the worker"
			for _, check := range cp.Validation {
				if check.Command == command {
					status = check.Status
					break
				}
			}
			fmt.Fprintf(&b, "- `%s` — %s\n", command, status)
		}
	}
	b.WriteString("\n## Reviews\n\n")
	if len(cp.Reviews) == 0 {
		b.WriteString("_No review rounds recorded._\n")
	} else {
		b.WriteString("| Phase | Reviewer | Blocking | Important | Suggestions | Disposition |\n|---|---|---|---|---|---|\n")
		for _, review := range cp.Reviews {
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %d | %s |\n",
				review.Phase, review.Agent, len(review.Blocking), len(review.Important),
				len(review.Suggestions), review.Disposition)
		}
	}
	if cp.ReviewSkipped != "" {
		fmt.Fprintf(&b, "\n> %s. Plan-review findings are listed above; the final diff had no reviewer check.\n", cp.ReviewSkipped)
	}
	b.WriteString("\n## Follow-ups\n\n")
	hasFollowUp := false
	for _, review := range cp.Reviews {
		for _, finding := range review.Suggestions {
			hasFollowUp = true
			fmt.Fprintf(&b, "- [%s] %s", review.Agent, finding.Summary)
			if finding.Location != "" {
				fmt.Fprintf(&b, " — `%s`", finding.Location)
			}
			if finding.Recommendation != "" {
				fmt.Fprintf(&b, " — %s", finding.Recommendation)
			}
			b.WriteString("\n")
		}
	}
	if len(cp.FollowUpIssues) > 0 {
		fmt.Fprintf(&b, "\nFiled as %s.\n", joinInts(cp.FollowUpIssues))
	}
	if !hasFollowUp && len(cp.FollowUpIssues) == 0 {
		b.WriteString("None.\n")
	}
	if len(cp.ScopeChanges) > 0 {
		b.WriteString("\n## Scope change\n\nThe plan did not name these changed files; review the expanded scope before merging.\n\n")
		for _, path := range cp.ScopeChanges {
			fmt.Fprintf(&b, "- `%s`\n", path)
		}
	}
	if cp.GateReceipt != "" {
		b.WriteString("\n## Gates (local receipt)\n\n```\n" + strings.TrimSpace(cp.GateReceipt) + "\n```\n")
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

func escapeCell(s string) string {
	s = strings.ReplaceAll(s, "|", "\\|")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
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
