package work

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type fakeGitHub struct {
	issue     github.Issue
	comments  []string
	pulls     []string
	added     []string
	removed   []string
	prErr     error
	prBody    string
	prTitle   string
	prDraft   bool
	prHead    string
	listErr   error
	getErr    error
	issueByNo map[int]github.Issue
	created   []struct {
		title  string
		body   string
		labels []string
	}
}

func (f *fakeGitHub) ListOpenIssues(context.Context, string) ([]github.Issue, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return []github.Issue{f.issue}, nil
}
func (f *fakeGitHub) GetIssue(_ context.Context, number int) (*github.Issue, error) {
	if f.getErr != nil {
		return nil, f.getErr
	}
	if f.issueByNo != nil {
		if i, ok := f.issueByNo[number]; ok {
			return &i, nil
		}
	}
	return &f.issue, nil
}
func (f *fakeGitHub) AddLabels(_ context.Context, _ int, labels ...string) error {
	f.added = append(f.added, labels...)
	return nil
}
func (f *fakeGitHub) RemoveLabel(_ context.Context, _ int, label string) error {
	f.removed = append(f.removed, label)
	return nil
}
func (f *fakeGitHub) Comment(_ context.Context, _ int, body string) error {
	f.comments = append(f.comments, body)
	return nil
}
func (f *fakeGitHub) CreateIssue(_ context.Context, title, body string, labels []string) (int, error) {
	f.created = append(f.created, struct {
		title  string
		body   string
		labels []string
	}{title, body, labels})
	return 900 + len(f.created), nil
}

func (f *fakeGitHub) CreatePullRequest(_ context.Context, title, head, _, body string, draft bool) (int, string, error) {
	if f.prErr != nil {
		return 0, "", f.prErr
	}
	f.prTitle, f.prHead, f.prBody, f.prDraft = title, head, body, draft
	f.pulls = append(f.pulls, body)
	return 7, "https://example.test/pr/7", nil
}

type fakeRepo struct {
	dirty   bool
	diff    string
	changed []string
	commits []string
	pushed  string
}

func (f *fakeRepo) ResolveBase(context.Context, string) (string, error) { return "base-sha", nil }
func (f *fakeRepo) AddWorktree(_ context.Context, dir, _, _ string) error {
	return os.MkdirAll(dir, 0o755)
}
func (f *fakeRepo) HeadSHA(context.Context, string) (string, error) { return "commit-sha", nil }
func (f *fakeRepo) Dirty(context.Context, string) (bool, error)     { return f.dirty, nil }
func (f *fakeRepo) Diff(context.Context, string) (string, error)    { return f.diff, nil }
func (f *fakeRepo) DiffFrom(context.Context, string, string) (string, error) {
	return f.diff, nil
}
func (f *fakeRepo) ChangedSince(context.Context, string, string) ([]string, error) {
	return f.changed, nil
}
func (f *fakeRepo) MergeBase(context.Context, string, string) (string, error) {
	return "base-sha", nil
}
func (f *fakeRepo) CommitAll(_ context.Context, _, message, _, _ string) (string, error) {
	f.commits = append(f.commits, message)
	f.dirty = false
	return "commit-sha", nil
}
func (f *fakeRepo) Push(_ context.Context, _, branch string) error {
	f.pushed = branch
	return nil
}

type modelRunner struct {
	repo *fakeRepo
	reqs []runner.RunRequest
	fn   func(model, prompt string) (string, error)
}

func (r *modelRunner) Run(_ context.Context, req runner.RunRequest) (runner.RunResult, error) {
	r.reqs = append(r.reqs, req)
	out, err := r.fn(req.Model, req.Prompt)
	return runner.RunResult{RawOutput: out, Model: req.Model}, err
}

type fakeRunner struct {
	repo   *fakeRepo
	script func(prompt string) (string, error)
	calls  []string
	reqs   []runner.RunRequest
}

func (f *fakeRunner) Run(_ context.Context, req runner.RunRequest) (runner.RunResult, error) {
	f.calls = append(f.calls, req.Prompt)
	f.reqs = append(f.reqs, req)
	out, err := f.script(req.Prompt)
	return runner.RunResult{RawOutput: out, Model: req.Model}, err
}

func jsonBlock(v any) string {
	b, _ := json.Marshal(v)
	return runner.JSONBegin + "\n" + string(b) + "\n" + runner.JSONEnd
}

func happyScript(repo *fakeRepo) func(string) (string, error) {
	return func(prompt string) (string, error) {
		switch {
		case strings.Contains(prompt, "triaging one issue"):
			return jsonBlock(TriageResult{Outcome: "ready", Scope: "Do the thing.",
				AcceptanceCriteria: []string{"the thing works"}}), nil
		case strings.Contains(prompt, "Write an implementation plan"):
			return "## Plan\n\n### Task T1: implement the thing (AC1)\nFiles: src/thing.go\nFocused validation: go test ./...", nil
		case strings.Contains(prompt, "Review the plan"),
			strings.Contains(prompt, "Review the implementation diff"):
			return jsonBlock(reviewReport{}), nil
		case strings.Contains(prompt, "Implement the approved plan"):
			repo.dirty = true
			return "changed src/thing.go", nil
		default:
			return "", nil
		}
	}
}

func testDeployment(t *testing.T, commands []string) *config.Deployment {
	t.Helper()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, "agents", "triage.md"), "Act as the product manager.")
	mustWrite(t, filepath.Join(dir, "agents", "architect.md"), "Act as the software architect.")
	cfg := config.Config{
		Repo: config.RepoConfig{GitHub: "owner/repo", Path: dir, BaseBranch: "main"},
		GitHub: config.GitHubConfig{TokenEnv: "TOKEN", IssueLabels: []string{"agent-scan"},
			SyncIntervalMinutes: 15},
		Runners:  map[string]config.RunnerCmd{"opencode": {Command: "opencode"}},
		Defaults: config.Defaults{Runner: "opencode", Model: "test-model", TimeoutMinutes: 1},
		Triage:   config.Triage{Runner: "opencode"},
		Modes: config.ModesConfig{Work: &config.WorkConfig{
			Enabled: true, QueueLabel: "agent:ready", ValidationCommands: commands,
			DraftPR: true, ReviewTimeoutMinutes: 1,
			Profiles: []config.WorkProfile{
				{ID: "product-manager", File: "agents/triage.md", Phases: []string{"triage"}},
				{ID: "software-architect", File: "agents/architect.md", Phases: []string{"plan_review"}},
			},
		}},
	}
	if err := cfg.Validate(dir); err != nil {
		t.Fatalf("validate: %v", err)
	}
	return &config.Deployment{Dir: dir, Config: cfg}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTestEngine(t *testing.T, commands []string, gh *fakeGitHub, repo *fakeRepo, fr *fakeRunner) (*Engine, *store.Store) {
	t.Helper()
	dep := testDeployment(t, commands)
	st, err := store.Open(filepath.Join(dep.Dir, "var", "agents.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := newEngine(dep, st, gh, repo, fr)
	if err != nil {
		t.Fatal(err)
	}
	e.log = os.Stderr
	return e, st
}

func TestWorktreeRootIsAbsolute(t *testing.T) {
	e := &Engine{dep: &config.Deployment{Dir: "."},
		cfg: &config.WorkConfig{WorktreeDir: "var/worktrees"}}
	if !filepath.IsAbs(e.worktreeRoot()) {
		t.Fatalf("worktree root %q is relative", e.worktreeRoot())
	}
}

func TestRunOnceHappyPath(t *testing.T) {
	repo := &fakeRepo{dirty: false, diff: "diff --git a/src/thing.go b/src/thing.go"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	job, err := st.GetJob(42)
	if err != nil {
		t.Fatal(err)
	}
	if job.State != stateDone {
		t.Fatalf("state = %q, want done", job.State)
	}
	if len(gh.pulls) != 1 || gh.prHead != "agent/issue-42" || !gh.prDraft {
		t.Fatalf("pull request = %+v head=%q draft=%v", gh.pulls, gh.prHead, gh.prDraft)
	}
	if !strings.Contains(gh.prBody, "the thing works") {
		t.Fatalf("PR body missing criterion: %s", gh.prBody)
	}
	if len(repo.commits) != 1 || repo.pushed != "agent/issue-42" {
		t.Fatalf("commits=%v pushed=%q", repo.commits, repo.pushed)
	}
	var planned, implemented bool
	for _, call := range fr.calls {
		planned = planned || strings.Contains(call, "Write an implementation plan")
		implemented = implemented || strings.Contains(call, "Implement the approved plan")
	}
	if !planned || !implemented {
		t.Fatalf("workflow skipped a stage: planned=%v implemented=%v", planned, implemented)
	}
	reviews := 0
	for _, req := range fr.reqs {
		if strings.Contains(req.Prompt, "Review the plan") ||
			strings.Contains(req.Prompt, "Review the implementation diff") {
			reviews++
			if !req.ReadOnly {
				t.Fatalf("review was not read-only: %+v", req)
			}
			if req.Timeout > 30*time.Minute {
				t.Fatalf("review timeout not bounded: %+v", req)
			}
		}
	}
	if reviews == 0 {
		t.Fatal("workflow ran no reviews")
	}
}

func TestStageModelsAreUsed(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	e.cfg.Models = map[string]string{
		"triage": "p/triage", "planning": "p/plan", "review": "p/review", "implementation": "p/impl",
	}
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	want := map[string]string{
		"triaging one issue":           "p/triage",
		"Write an implementation plan": "p/plan",
		"Review the plan":              "p/review",
		"Implement the approved plan":  "p/impl",
	}
	seen := map[string]string{}
	for _, req := range fr.reqs {
		for marker := range want {
			if strings.Contains(req.Prompt, marker) {
				seen[marker] = req.Model
			}
		}
	}
	for marker, model := range want {
		if seen[marker] != model {
			t.Fatalf("%q used model %q, want %q", marker, seen[marker], model)
		}
	}
}

func TestModelFallbackOnLimit(t *testing.T) {
	mr := &modelRunner{repo: &fakeRepo{}, fn: func(model, _ string) (string, error) {
		switch model {
		case "free#max":
			return "", &runner.LimitError{Message: "free limit"}
		case "paid#max":
			return "ok", nil
		default:
			return "", errors.New("unexpected model " + model)
		}
	}}
	e := &Engine{
		cfg: &config.WorkConfig{
			Models:         map[string]string{"planning": "free#max"},
			ModelFallbacks: map[string]string{"planning": "paid#max"},
		},
		model: "default", repo: &fakeRepo{}, run: mr,
		timeout: time.Minute, log: os.Stderr,
	}
	out, err := e.askReadOnly(context.Background(), t.TempDir(), "p", e.modelsFor("planning"))
	if err != nil || out != "ok" {
		t.Fatalf("fallback failed: out=%q err=%v", out, err)
	}
	if len(mr.reqs) != 2 || mr.reqs[0].Model != "free#max" || mr.reqs[1].Model != "paid#max" {
		t.Fatalf("models tried = %+v", mr.reqs)
	}
}

func TestUsageLimitDoesNotPark(t *testing.T) {
	repo := &fakeRepo{}
	fr := &fakeRunner{repo: repo}
	fr.script = func(string) (string, error) {
		return "", &runner.LimitError{Message: "OpenCode Go 5 hour usage limit reached"}
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); !runner.IsLimit(err) {
		t.Fatalf("RunOnce error = %v, want a limit error", err)
	}
	job, _ := st.GetJob(42)
	if job == nil || job.State != stateQueued {
		t.Fatalf("job state = %+v, want queued", job)
	}
	if contains(gh.added, e.cfg.BlockedLabel) {
		t.Fatalf("limit parked the job with labels %v", gh.added)
	}
	if !contains(gh.removed, e.cfg.InProgressLabel) {
		t.Fatalf("in-progress label was not released: %v", gh.removed)
	}
}

func TestEscalationUsesStrongerPlanAndReview(t *testing.T) {
	huge := "## Plan\n### Task T1: do it (AC1)\nFiles: a.py,b.py,c.py\n" + strings.Repeat("x", 300)
	short := "## Plan\n### Task T1: do it (AC1)\nFiles: a.py\nFocused validation: go test ./..."
	repo := &fakeRepo{diff: "diff"}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, &fakeRunner{repo: repo})
	mr := &modelRunner{repo: repo, fn: func(model, prompt string) (string, error) {
		switch {
		case strings.Contains(prompt, "triaging one issue"):
			return jsonBlock(TriageResult{Outcome: "ready", Scope: "Do it.",
				AcceptanceCriteria: []string{"it works"}}), nil
		case strings.Contains(prompt, "exceeded the simple-plan budget"):
			return short, nil
		case strings.Contains(prompt, "Write an implementation plan"):
			return huge, nil
		case strings.Contains(prompt, "Review the plan"),
			strings.Contains(prompt, "Review the implementation diff"):
			return jsonBlock(reviewReport{}), nil
		case strings.Contains(prompt, "Implement the approved plan"):
			repo.dirty = true
			return "done", nil
		default:
			return "", errors.New("unexpected prompt: " + prompt[:min(40, len(prompt))])
		}
	}}
	e.run = mr
	e.cfg.Models = map[string]string{
		"triage": "deep/triage", "planning": "deep/plan",
		"review": "deep/review", "implementation": "paid/impl",
	}
	e.escalation = &config.EscalationConfig{
		Enabled: true, PlanningModel: "mini/plan", ReviewModel: "mini/high",
		PlanBytes: 200, Criteria: 10, Files: 10,
	}
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	seen := map[string]bool{}
	for _, req := range mr.reqs {
		seen[req.Model] = true
	}
	for _, want := range []string{"deep/triage", "deep/plan", "mini/plan", "mini/high", "paid/impl"} {
		if !seen[want] {
			t.Fatalf("model %q was not used: %+v", want, mr.reqs)
		}
	}
	job, _ := st.GetJob(42)
	if !strings.Contains(job.Checkpoint, `"escalated_model":"mini/high"`) {
		t.Fatalf("checkpoint missing escalated model: %s", job.Checkpoint)
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestPlanCapRejectsStillLongPlan(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	huge := "## Plan\n### Task T1: do it (AC1)\nFiles: x\n" + strings.Repeat("x", 600)
	fr.script = func(prompt string) (string, error) {
		switch {
		case strings.Contains(prompt, "triaging one issue"):
			return jsonBlock(TriageResult{Outcome: "ready", Scope: "Do it.",
				AcceptanceCriteria: []string{"it works"}}), nil
		case strings.Contains(prompt, "Write an implementation plan"),
			strings.Contains(prompt, "too long for review"):
			return huge, nil
		default:
			return "", nil
		}
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	e.planMaxBytes = 200
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	job, _ := st.GetJob(42)
	if job.State != stateBlocked {
		t.Fatalf("state = %q, want blocked", job.State)
	}
	if !strings.Contains(job.Error, "maximum") {
		t.Fatalf("error does not name the cap: %q", job.Error)
	}
}

func TestRetrospectiveFilesImprovementIssue(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	base := happyScript(repo)
	fr.script = func(prompt string) (string, error) {
		if strings.Contains(prompt, "You are the retrospective step") {
			return jsonBlock(retroResult{Summary: "The run was clean.",
				Issues: []retroIssue{{Title: "Improve the worker prompt",
					Body: "The plan was longer than needed.", Evidence: "plan length"}}}), nil
		}
		return base(prompt)
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	e.retro = &retroConfig{label: "agent-improvement", maxIssues: 1, timeout: time.Minute,
		instructions: defaultRetroInstructions}
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(gh.created) != 1 {
		t.Fatalf("created %d improvement issues, want 1", len(gh.created))
	}
	if gh.created[0].title != "Improve the worker prompt" ||
		!contains(gh.created[0].labels, "agent-improvement") {
		t.Fatalf("created issue = %+v", gh.created[0])
	}
	job, _ := st.GetJob(42)
	if !strings.Contains(job.Checkpoint, "The run was clean.") {
		t.Fatalf("checkpoint missing retrospective summary: %s", job.Checkpoint)
	}
}

func TestNeedsInfoParksWithoutPublishing(t *testing.T) {
	repo := &fakeRepo{}
	fr := &fakeRunner{repo: repo}
	fr.script = func(string) (string, error) {
		return jsonBlock(TriageResult{Outcome: "needs_info",
			Questions: []string{"Which actor may approve this?"}}), nil
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 7, Title: "Unclear", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	job, _ := st.GetJob(7)
	if job.State != stateNeedsInfo {
		t.Fatalf("state = %q, want needs_info", job.State)
	}
	if len(gh.pulls) != 0 {
		t.Fatal("published a PR for an unresolved issue")
	}
	if !contains(gh.added, "agent:needs-human") {
		t.Fatalf("labels added = %v", gh.added)
	}
	if len(gh.comments) == 0 || !strings.Contains(gh.comments[0], "Which actor") {
		t.Fatalf("comments = %v", gh.comments)
	}
}

func TestValidationFailureBlocksAfterRepair(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 9, Title: "Break", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"false"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	job, _ := st.GetJob(9)
	if job.State != stateBlocked {
		t.Fatalf("state = %q, want blocked", job.State)
	}
	if len(gh.pulls) != 0 {
		t.Fatal("published a PR with failing validation")
	}
	if !contains(gh.added, "agent:blocked") {
		t.Fatalf("labels added = %v", gh.added)
	}
}

func TestRunOnceSkipsClaimedIssue(t *testing.T) {
	repo := &fakeRepo{}
	fr := &fakeRunner{repo: repo, script: happyScript(repo)}
	gh := &fakeGitHub{issue: github.Issue{Number: 3, Title: "Busy",
		Labels: []string{"agent:ready", "agent:in-progress"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	issue, err := e.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if issue != nil {
		t.Fatalf("claimed %d, want none", issue.Number)
	}
}

func TestProcessIssueSurfacesUnknownIssue(t *testing.T) {
	repo := &fakeRepo{}
	fr := &fakeRunner{repo: repo, script: happyScript(repo)}
	gh := &fakeGitHub{issueByNo: map[int]github.Issue{}, issue: github.Issue{Number: 1}}
	gh.getErr = errors.New("boom")
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if err := e.ProcessIssue(context.Background(), 99); err == nil {
		t.Fatal("expected an error")
	}
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func TestPlanMustMapEveryCriterion(t *testing.T) {
	repo := &fakeRepo{dirty: false}
	fr := &fakeRunner{repo: repo}
	fr.script = func(prompt string) (string, error) {
		switch {
		case strings.Contains(prompt, "triaging one issue"):
			return jsonBlock(TriageResult{Outcome: "ready", Scope: "Do it.",
				AcceptanceCriteria: []string{"it works"}}), nil
		case strings.Contains(prompt, "Write an implementation plan"),
			strings.Contains(prompt, "too long for review"):
			return "## Plan\n\n### Task T1: implement the thing\nFiles: src/thing.go\nFocused validation: go test ./...", nil
		default:
			return "", nil
		}
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, st := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	job, _ := st.GetJob(42)
	if job.State != stateBlocked || !strings.Contains(job.Error, "AC1") {
		t.Fatalf("job = %+v, want blocked on missing AC1", job)
	}
}

func TestSkipChangeReviewIsOverriddenBySecurityLabel(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready", "agent:security"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	e.cfg.SkipChangeReview = true
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if strings.Contains(gh.prBody, "change review skipped by config") {
		t.Fatalf("security ticket shipped without a change review: %s", gh.prBody)
	}
	if !strings.Contains(gh.prBody, "| change |") {
		t.Fatalf("PR body lacks the change-review row: %s", gh.prBody)
	}
}

func TestPublishTicksVerifiedCriterionAndRecordsScope(t *testing.T) {
	repo := &fakeRepo{diff: "diff", changed: []string{"src/thing.go", "src/extra.go"}}
	fr := &fakeRunner{repo: repo}
	base := happyScript(repo)
	fr.script = func(prompt string) (string, error) {
		if strings.Contains(prompt, "auditing one finished implementation") {
			return jsonBlock(evidenceReport{Criteria: []CriterionEvidence{{
				ID: "AC1", Status: "verified", Evidence: "go test ./... passed (the thing works)"}}}), nil
		}
		return base(prompt)
	}
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(gh.prBody, "- [x] **AC1**") ||
		!strings.Contains(gh.prBody, "go test ./... passed") {
		t.Fatalf("PR body does not tick AC1 with evidence: %s", gh.prBody)
	}
	if !strings.Contains(gh.prBody, "## Scope change") || !strings.Contains(gh.prBody, "src/extra.go") {
		t.Fatalf("PR body does not record the scope change: %s", gh.prBody)
	}
}

func TestPublishLeavesUnverifiedCriterionUnticked(t *testing.T) {
	repo := &fakeRepo{diff: "diff"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !strings.Contains(gh.prBody, "- [ ] **AC1**") || !strings.Contains(gh.prBody, "not verified") {
		t.Fatalf("PR body claimed verification without evidence: %s", gh.prBody)
	}
}

type spawnOnceRunner struct {
	calls int
}

func (r *spawnOnceRunner) Run(_ context.Context, req runner.RunRequest) (runner.RunResult, error) {
	r.calls++
	if r.calls == 1 {
		return runner.RunResult{}, &runner.SpawnError{Bytes: len(req.Prompt), Err: errors.New("argument list too long")}
	}
	return runner.RunResult{RawOutput: "ok", Model: req.Model}, nil
}

func TestSpawnFailureIsRetriedWithCompactedPrompt(t *testing.T) {
	e := &Engine{
		cfg:        &config.WorkConfig{},
		model:      "m",
		repo:       &fakeRepo{},
		run:        &spawnOnceRunner{},
		timeout:    time.Minute,
		retrySpawn: true,
		log:        os.Stderr,
	}
	out, err := e.ask(context.Background(), t.TempDir(), strings.Repeat("x", 200000), false, []string{"m"})
	if err != nil || out != "ok" {
		t.Fatalf("spawn retry failed: out=%q err=%v", out, err)
	}
}

func TestCheckpointCommitRunsBeforeValidation(t *testing.T) {
	repo := &fakeRepo{dirty: false, diff: "diff"}
	fr := &fakeRunner{repo: repo}
	fr.script = happyScript(repo)
	gh := &fakeGitHub{issue: github.Issue{Number: 42, Title: "Do the thing",
		Body: "Please do the thing.", Labels: []string{"agent:ready"}}}
	e, _ := newTestEngine(t, []string{"true"}, gh, repo, fr)
	if _, err := e.RunOnce(context.Background()); err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if len(repo.commits) == 0 || !strings.Contains(repo.commits[0], "implementation") {
		t.Fatalf("implementation was not checkpointed: %v", repo.commits)
	}
}
