// Package work implements the issue-worker mode: it turns a labelled GitHub
// issue into a branch, a reviewed implementation, validation evidence, and a
// draft pull request. It shares the scanner's deployment, runner, store,
// GitHub client, and repository primitives.
package work

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/store"
)

// GitHub is the subset of the GitHub client the worker needs. Tests provide a
// fake; the production adapter is *github.Client.
type GitHub interface {
	ListOpenIssues(ctx context.Context, label string) ([]github.Issue, error)
	GetIssue(ctx context.Context, number int) (*github.Issue, error)
	AddLabels(ctx context.Context, number int, labels ...string) error
	RemoveLabel(ctx context.Context, number int, label string) error
	Comment(ctx context.Context, number int, body string) error
	CreatePullRequest(ctx context.Context, title, head, base, body string, draft bool) (int, string, error)
	CreateIssue(ctx context.Context, title, body string, labels []string) (int, error)
}

// Repo is the git subset the worker needs. The production adapter is
// gitRepo, wrapping *gitrepo.Repo.
type Repo interface {
	ResolveBase(ctx context.Context, branch string) (string, error)
	AddWorktree(ctx context.Context, dir, branch, baseSHA string) error
	HeadSHA(ctx context.Context, dir string) (string, error)
	Dirty(ctx context.Context, dir string) (bool, error)
	Diff(ctx context.Context, dir string) (string, error)
	DiffFrom(ctx context.Context, dir, baseSHA string) (string, error)
	ChangedSince(ctx context.Context, dir, baseSHA string) ([]string, error)
	MergeBase(ctx context.Context, dir, ref string) (string, error)
	CommitAll(ctx context.Context, dir, message, userName, userEmail string) (string, error)
	Push(ctx context.Context, dir, branch string) error
}

const (
	stateQueued          = "queued"
	stateTriaging        = "triaging"
	statePlanning        = "planning"
	stateReviewingPlan   = "reviewing_plan"
	stateImplementing    = "implementing"
	stateValidating      = "validating"
	stateReviewingChange = "reviewing_change"
	statePublishing      = "publishing"
	stateDone            = "done"
	stateNeedsInfo       = "needs_info"
	stateBlocked         = "blocked"
)

// Checkpoint is everything a resumed job needs beyond the job row.
type Checkpoint struct {
	Scope              string              `json:"scope,omitempty"`
	AcceptanceCriteria []string            `json:"acceptance_criteria,omitempty"`
	Questions          []string            `json:"questions,omitempty"`
	Plan               string              `json:"plan,omitempty"`
	BaseSHA            string              `json:"base_sha,omitempty"`
	CommitSHA          string              `json:"commit_sha,omitempty"`
	Reviews            []Review            `json:"reviews,omitempty"`
	Validation         []ValidationCheck   `json:"validation,omitempty"`
	CriterionEvidence  []CriterionEvidence `json:"criterion_evidence,omitempty"`
	ModelAttribution   []string            `json:"model_attribution,omitempty"`
	EscalatedModel     string              `json:"escalated_model,omitempty"`
	Retrospective      string              `json:"retrospective,omitempty"`
	RetroIssues        []int               `json:"retro_issues,omitempty"`
	ScopeChanges       []string            `json:"scope_changes,omitempty"`
	FollowUpIssues     []int               `json:"follow_up_issues,omitempty"`
	ReviewSkipped      string              `json:"review_skipped,omitempty"`
	GateReceipt        string              `json:"gate_receipt,omitempty"`
}

// CriterionEvidence records what actually proved one acceptance criterion,
// independent of the plan's claim about it.
type CriterionEvidence struct {
	ID       string `json:"id"`
	Status   string `json:"status"` // verified | partial | unverified
	Evidence string `json:"evidence"`
	Command  string `json:"command,omitempty"`
}

type Review struct {
	Agent       string    `json:"agent"`
	Phase       string    `json:"phase,omitempty"` // plan | risk | change
	Blocking    []Finding `json:"blocking"`
	Important   []Finding `json:"important"`
	Suggestions []Finding `json:"suggestions"`
	Disposition string    `json:"disposition,omitempty"`
}

type Finding struct {
	Summary        string `json:"summary"`
	Details        string `json:"details"`
	Location       string `json:"location,omitempty"`
	Recommendation string `json:"recommendation,omitempty"`
}

type ValidationCheck struct {
	Command    string `json:"command"`
	Status     string `json:"status"`
	Evidence   string `json:"evidence,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

type profile struct {
	id           string
	instructions string
	phases       map[string]bool
	when         []*regexp.Regexp
}

type Engine struct {
	dep               *config.Deployment
	cfg               *config.WorkConfig
	store             *store.Store
	gh                GitHub
	repo              Repo
	run               runner.Runner
	model             string
	timeout           time.Duration
	validationTimeout time.Duration
	reviewTimeout     time.Duration
	planMaxBytes      int
	planMaxLines      int
	retrySpawn        bool
	runPlanValidation bool
	escalation        *config.EscalationConfig
	profiles          []profile
	triageIndex       int
	retro             *retroConfig
	log               io.Writer
}

type retroConfig struct {
	label        string
	maxIssues    int
	timeout      time.Duration
	instructions string
}

// New builds the worker from the shared scan environment.
func New(env *scan.Env) (*Engine, error) {
	r, ok := env.Runners[env.Dep.Config.Defaults.Runner]
	if !ok {
		return nil, fmt.Errorf("unknown runner %q", env.Dep.Config.Defaults.Runner)
	}
	return newEngine(env.Dep, env.Store, env.GH, env.Repo, r)
}

func newEngine(dep *config.Deployment, st *store.Store, gh GitHub, repo Repo, r runner.Runner) (*Engine, error) {
	cfg := dep.Config.Work()
	if cfg == nil || !cfg.Enabled {
		return nil, errors.New("work mode is not enabled")
	}
	e := &Engine{
		dep: dep, cfg: cfg, store: st,
		gh: gh, repo: repo,
		run: r, model: dep.Config.Defaults.Model,
		timeout:           time.Duration(cfg.TimeoutMinutes) * time.Minute,
		validationTimeout: time.Duration(cfg.ValidationTimeoutMin) * time.Minute,
		reviewTimeout:     time.Duration(cfg.ReviewTimeoutMinutes) * time.Minute,
		planMaxBytes:      cfg.PlanMaxBytes,
		planMaxLines:      cfg.PlanMaxLines,
		retrySpawn:        cfg.RetrySpawnFailures == nil || *cfg.RetrySpawnFailures,
		runPlanValidation: cfg.RunPlanValidation == nil || *cfg.RunPlanValidation,
		escalation:        cfg.Escalation,
		triageIndex:       -1,
		log:               os.Stderr,
	}
	for _, p := range cfg.Profiles {
		raw, err := os.ReadFile(filepath.Join(dep.Dir, p.File))
		if err != nil {
			return nil, fmt.Errorf("work profile %q: %w", p.ID, err)
		}
		pr := profile{id: p.ID, instructions: strings.TrimSpace(string(raw)),
			phases: map[string]bool{}}
		for _, phase := range p.Phases {
			pr.phases[phase] = true
		}
		for _, pattern := range p.When {
			re, err := regexp.Compile(pattern)
			if err != nil {
				return nil, fmt.Errorf("work profile %q: bad when regex: %w", p.ID, err)
			}
			pr.when = append(pr.when, re)
		}
		e.profiles = append(e.profiles, pr)
		if pr.phases["triage"] && e.triageIndex < 0 {
			e.triageIndex = len(e.profiles) - 1
		}
	}
	if e.triageIndex < 0 {
		return nil, errors.New("work mode needs a triage profile")
	}
	if rc := cfg.Retrospective; rc != nil && rc.Enabled {
		instructions := defaultRetroInstructions
		if rc.Prompt != "" {
			raw, err := os.ReadFile(filepath.Join(dep.Dir, rc.Prompt))
			if err != nil {
				return nil, fmt.Errorf("retrospective prompt: %w", err)
			}
			instructions = strings.TrimSpace(string(raw))
		}
		e.retro = &retroConfig{
			label: rc.Label, maxIssues: rc.MaxIssues,
			timeout:      time.Duration(rc.TimeoutMinutes) * time.Minute,
			instructions: instructions,
		}
	}
	return e, nil
}

func (e *Engine) logf(format string, args ...any) {
	fmt.Fprintf(e.log, "[work] "+format+"\n", args...)
}

// RunOnce claims and processes at most one queued issue.
func (e *Engine) RunOnce(ctx context.Context) (*github.Issue, error) {
	issues, err := e.gh.ListOpenIssues(ctx, e.cfg.QueueLabel)
	if err != nil {
		return nil, err
	}
	for _, issue := range issues {
		if hasAnyLabel(issue.Labels, e.cfg.InProgressLabel, e.cfg.NeedsInfoLabel, e.cfg.BlockedLabel) {
			continue
		}
		job, err := e.store.GetJob(issue.Number)
		if err != nil {
			return nil, err
		}
		if job != nil && (job.State == stateDone || job.State == stateBlocked || job.State == stateNeedsInfo || job.State == "pr_open") {
			continue
		}
		return &issue, e.Process(ctx, issue)
	}
	return nil, nil
}

// Process runs an issue from its current checkpoint to a parked or published
// state. Every stage persists before the next starts.
func (e *Engine) Process(ctx context.Context, issue github.Issue) error {
	defer e.maybeRetrospect(issue)
	job, err := e.store.GetJob(issue.Number)
	if err != nil {
		return err
	}
	if job == nil {
		job, err = e.store.CreateJob(issue.Number, issue.Title, stateQueued)
		if err != nil {
			return err
		}
	}
	_ = e.gh.AddLabels(ctx, issue.Number, e.cfg.InProgressLabel)
	if job.Title == "" {
		job.Title = issue.Title
	}
	if job.Branch == "" {
		job.Branch = fmt.Sprintf("%s%d", e.cfg.BranchPrefix, issue.Number)
	}
	if job.Worktree == "" {
		job.Worktree = filepath.Join(e.worktreeRoot(), fmt.Sprintf("issue-%d", issue.Number))
	}
	if err := e.ensureWorktree(ctx, job); err != nil {
		return e.park(ctx, job, stateBlocked, "prepare worktree", err)
	}
	if err := e.store.UpdateJob(job); err != nil {
		return err
	}

	for i := 0; i < 24; i++ {
		cp := loadCheckpoint(job)
		before := job.State
		var stageErr error
		switch job.State {
		case stateQueued:
			stageErr = e.triage(ctx, issue, job, cp)
		case statePlanning:
			stageErr = e.plan(ctx, issue, job, cp)
		case stateReviewingPlan:
			stageErr = e.reviewPlan(ctx, issue, job, cp)
		case stateImplementing:
			stageErr = e.implement(ctx, issue, job, cp)
		case stateValidating:
			stageErr = e.validate(ctx, issue, job, cp)
		case stateReviewingChange:
			stageErr = e.reviewChange(ctx, issue, job, cp)
		case statePublishing:
			stageErr = e.publish(ctx, issue, job, cp)
		case stateDone, stateBlocked, stateNeedsInfo:
			return nil
		default:
			return fmt.Errorf("unknown job state %q", job.State)
		}
		if stageErr != nil {
			if runner.IsLimit(stageErr) {
				_ = e.gh.RemoveLabel(ctx, issue.Number, e.cfg.InProgressLabel)
				return stageErr
			}
			if isRetryable(stageErr) && job.Attempts < e.cfg.MaxAttempts {
				job.Attempts++
				e.checkpointCommit(ctx, job, job.State+" retry")
				_ = e.gh.RemoveLabel(ctx, issue.Number, e.cfg.InProgressLabel)
				_ = e.gh.Comment(ctx, issue.Number, fmt.Sprintf(
					"Transient failure at `%s` (attempt %d of %d); the worker will retry from this checkpoint.\n\n```\n%s\n```",
					job.State, job.Attempts, e.cfg.MaxAttempts, stageErr))
				if err := e.store.UpdateJob(job); err != nil {
					return err
				}
				e.logf("#%d transient failure at %s, retrying: %v", issue.Number, job.State, stageErr)
				return nil
			}
			e.checkpointCommit(ctx, job, job.State+" blocked")
			return e.park(ctx, job, stateBlocked, job.State, stageErr)
		}
		if job.State == stateDone || job.State == stateBlocked || job.State == stateNeedsInfo {
			return nil
		}
		next, err := e.store.GetJob(issue.Number)
		if err != nil {
			return err
		}
		if next == nil || next.State == before {
			return fmt.Errorf("workflow made no progress at %q", before)
		}
		job = next
	}
	return fmt.Errorf("workflow did not settle after 24 transitions")
}

func (e *Engine) ensureWorktree(ctx context.Context, job *store.Job) error {
	cp := loadCheckpoint(job)
	base, err := e.repo.ResolveBase(ctx, e.cfg.BaseBranch)
	if err != nil {
		return err
	}
	cp.BaseSHA = base
	job.Checkpoint = mustJSON(cp)
	if err := os.MkdirAll(filepath.Dir(job.Worktree), 0o755); err != nil {
		return err
	}
	return e.repo.AddWorktree(ctx, job.Worktree, job.Branch, base)
}

func (e *Engine) worktreeRoot() string {
	if filepath.IsAbs(e.cfg.WorktreeDir) {
		return e.cfg.WorktreeDir
	}
	// Absolute: git resolves a worktree path relative to the target repo,
	// while later commands run from the deployment process. A relative path
	// would create the worktree in two different places.
	abs, err := filepath.Abs(filepath.Join(e.dep.Dir, e.cfg.WorktreeDir))
	if err != nil {
		return filepath.Join(e.dep.Dir, e.cfg.WorktreeDir)
	}
	return abs
}

func (e *Engine) park(ctx context.Context, job *store.Job, state, stage string, cause error) error {
	body := fmt.Sprintf("## Agents work stopped\n\nStage: `%s`\n\n```\n%s\n```\n", stage, cause)
	_ = e.gh.Comment(ctx, job.IssueNumber, body)
	_ = e.gh.RemoveLabel(ctx, job.IssueNumber, e.cfg.InProgressLabel)
	label := e.cfg.BlockedLabel
	if state == stateNeedsInfo {
		label = e.cfg.NeedsInfoLabel
	}
	_ = e.gh.AddLabels(ctx, job.IssueNumber, label)
	_ = e.store.FinishJob(job.IssueNumber, state, cause.Error())
	_ = e.store.AddJobEvent(job.IssueNumber, state, cause.Error())
	e.logf("#%d parked at %s: %v", job.IssueNumber, state, cause)
	return nil
}

func (e *Engine) transition(job *store.Job, state, detail string) error {
	job.State = state
	job.Error = ""
	// A successful stage starts a fresh retry budget for the next stage.
	job.Attempts = 0
	if err := e.store.UpdateJob(job); err != nil {
		return err
	}
	return e.store.AddJobEvent(job.IssueNumber, state, detail)
}

// checkpointCommit commits the worktree as a durable handoff before a long or
// risky step. A killed worker then leaves a branch and a checkpoint instead of
// an uncommitted tree. It is best effort: failing to commit must not hide the
// stage error that caused the park.
func (e *Engine) checkpointCommit(ctx context.Context, job *store.Job, phase string) string {
	dirty, err := e.repo.Dirty(ctx, job.Worktree)
	if err != nil || !dirty {
		if err != nil {
			e.logf("#%d checkpoint check failed: %v", job.IssueNumber, err)
		}
		return ""
	}
	sha, err := e.repo.CommitAll(ctx, job.Worktree,
		fmt.Sprintf("WIP #%d: %s", job.IssueNumber, phase),
		e.cfg.GitUserName, e.cfg.GitUserEmail)
	if err != nil {
		e.logf("#%d checkpoint commit failed: %v", job.IssueNumber, err)
		return ""
	}
	cp := loadCheckpoint(job)
	cp.CommitSHA = sha
	job.Checkpoint = mustJSON(cp)
	if err := e.store.UpdateJob(job); err != nil {
		e.logf("#%d checkpoint save failed: %v", job.IssueNumber, err)
	}
	e.logf("#%d checkpoint %s at %s", job.IssueNumber, phase, sha[:min(8, len(sha))])
	return sha
}

func isRetryable(err error) bool {
	text := strings.ToLower(err.Error())
	for _, marker := range []string{
		"signal: killed", "context deadline exceeded", "timed out",
		"connection reset", "temporary failure", "server closed idle connection",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// modelFor returns the configured model for a stage, falling back to the
// deployment default.
func (e *Engine) modelFor(stage string) string {
	if e.cfg.Models != nil {
		if model := e.cfg.Models[stage]; model != "" {
			return model
		}
	}
	return e.model
}

// modelsFor returns the stage's primary and optional fallback model, in order.
// A free model that hits its own limit falls through to the paid one.
func (e *Engine) modelsFor(stage string) []string {
	primary := e.modelFor(stage)
	out := []string{primary}
	if fallback := e.cfg.ModelFallbacks[stage]; fallback != "" && fallback != primary {
		out = append(out, fallback)
	}
	return out
}

func (e *Engine) planningModels(cp *Checkpoint) []string {
	if cp.EscalatedModel != "" && e.escalation != nil {
		return withFallback(e.escalation.PlanningModel, e.modelFor("planning"))
	}
	return e.modelsFor("planning")
}

func (e *Engine) reviewModels(cp *Checkpoint) []string {
	if cp.EscalatedModel != "" && e.escalation != nil {
		return withFallback(e.escalation.ReviewModel, e.modelFor("review"))
	}
	return e.modelsFor("review")
}

func withFallback(primary, fallback string) []string {
	out := []string{primary}
	if fallback != "" && fallback != primary {
		out = append(out, fallback)
	}
	return out
}

func (e *Engine) ask(ctx context.Context, worktree, prompt string, readOnly bool, models []string) (string, error) {
	var last error
	for _, model := range normalizedModels(models, e.model) {
		res, err := e.runPrompt(ctx, runner.RunRequest{
			Prompt: prompt, Model: model, WorkDir: worktree,
			Timeout: e.timeout, ReadOnly: readOnly,
		})
		if err == nil {
			return res.RawOutput, nil
		}
		last = err
	}
	if last == nil {
		last = errors.New("no model configured")
	}
	return "", last
}

// runPrompt runs one model call and retries a spawn-time failure once with a
// compacted prompt. A spawn failure is an infrastructure defect, not evidence
// about the ticket, so it must not consume the ticket's run.
func (e *Engine) runPrompt(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
	res, err := e.run.Run(ctx, req)
	if err == nil || !e.retrySpawn || !runner.IsSpawn(err) {
		return res, err
	}
	spawn := &runner.SpawnError{}
	if errors.As(err, &spawn) {
		e.logf("agent spawn failed (%d-byte prompt): %v; retrying with a compacted prompt", spawn.Bytes, err)
	} else {
		e.logf("agent spawn failed: %v; retrying with a compacted prompt", err)
	}
	select {
	case <-ctx.Done():
		return runner.RunResult{}, ctx.Err()
	case <-time.After(time.Second):
	}
	req.Prompt = compactPrompt(req.Prompt, 120000)
	return e.run.Run(ctx, req)
}

// compactPrompt keeps the instruction-heavy head and the trailing output
// contract, cutting the middle of an oversized prompt.
func compactPrompt(prompt string, limit int) string {
	if len(prompt) <= limit {
		return prompt
	}
	head := limit * 2 / 3
	tail := limit - head
	return prompt[:head] +
		"\n\n[... prompt compacted after a spawn failure; middle omitted ...]\n\n" +
		prompt[len(prompt)-tail:]
}

func (e *Engine) askReadOnly(ctx context.Context, worktree, prompt string, models []string) (string, error) {
	return e.askGuarded(ctx, worktree, prompt, e.timeout, models)
}

// askReview runs a review with a shorter timeout. The issue, plan, criteria,
// and diff are already in the prompt; the bound keeps a wandering review from
// stalling the queue.
func (e *Engine) askReview(ctx context.Context, worktree, prompt string, models []string) (string, error) {
	return e.askGuarded(ctx, worktree, prompt, e.reviewTimeout, models)
}

// askReviewTimed is askReview with a per-ticket budget. A timed-out review is
// retried once: a killed reviewer produced no verdict, so treating that as
// "skipped" would hide the only check of the final diff.
func (e *Engine) askReviewTimed(ctx context.Context, worktree, prompt string, timeout time.Duration, models []string) (string, error) {
	out, err := e.askGuarded(ctx, worktree, prompt, timeout, models)
	if err == nil || !isRetryable(err) || ctx.Err() != nil {
		return out, err
	}
	e.logf("review timed out after %s; retrying once", timeout)
	return e.askGuarded(ctx, worktree, prompt, timeout, models)
}

func (e *Engine) askGuarded(ctx context.Context, worktree, prompt string, timeout time.Duration, models []string) (string, error) {
	before, err := e.repo.Dirty(ctx, worktree)
	if err != nil {
		return "", err
	}
	var last error
	for _, model := range normalizedModels(models, e.model) {
		res, err := e.runPrompt(ctx, runner.RunRequest{
			Prompt: prompt, Model: model, WorkDir: worktree,
			Timeout: timeout, ReadOnly: true,
		})
		if err != nil {
			last = err
			continue
		}
		after, err := e.repo.Dirty(ctx, worktree)
		if err != nil {
			return "", err
		}
		if !before && after {
			return "", errors.New("read-only step modified the worktree")
		}
		return res.RawOutput, nil
	}
	if last == nil {
		last = errors.New("no model configured")
	}
	return "", last
}

func normalizedModels(models []string, fallback string) []string {
	out := make([]string, 0, len(models))
	for _, model := range models {
		if model != "" {
			out = append(out, model)
		}
	}
	if len(out) == 0 {
		out = append(out, fallback)
	}
	return out
}

func hasAnyLabel(labels []string, want ...string) bool {
	for _, l := range labels {
		for _, w := range want {
			if w != "" && l == w {
				return true
			}
		}
	}
	return false
}

func loadCheckpoint(job *store.Job) *Checkpoint {
	cp := &Checkpoint{}
	if job.Checkpoint != "" {
		_ = json.Unmarshal([]byte(job.Checkpoint), cp)
	}
	return cp
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

func runShell(ctx context.Context, dir, command string, timeout time.Duration) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "CI=1")
	out, err := cmd.CombinedOutput()
	if cctx.Err() == context.DeadlineExceeded {
		return string(out), fmt.Errorf("validation command timed out after %s", timeout)
	}
	if err != nil {
		return string(out), fmt.Errorf("%s", strings.TrimSpace(string(out)))
	}
	return string(out), nil
}
