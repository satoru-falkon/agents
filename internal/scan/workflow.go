package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

// Env bundles everything a scan run needs: the loaded deployment, the local
// store, the working repo, the GitHub client, and the configured runners
// keyed by name.
type Env struct {
	Dep     *config.Deployment
	Store   *store.Store
	Repo    *gitrepo.Repo
	GH      *github.Client
	Runners map[string]runner.Runner
}

// BuildEnv opens the deployment's store, marks any interrupted runs from a
// previous crash as failed, opens or clones the repo (depending on whether
// repo.path or repo.clone_url is configured), reads the GitHub token from
// the configured env var, and builds the runner set from config.Runners.
// The returned func closes the store; call it when done with the Env.
func BuildEnv(ctx context.Context, dep *config.Deployment) (*Env, func(), error) {
	st, err := store.Open(filepath.Join(dep.Dir, "var", "agents.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	if _, err := st.MarkInterrupted(); err != nil {
		st.Close()
		return nil, nil, err
	}

	var repo *gitrepo.Repo
	if dep.Config.Repo.Path != "" {
		repo, err = gitrepo.Open(dep.Config.Repo.Path)
	} else {
		repo, err = gitrepo.Ensure(ctx, dep.Config.Repo.CloneURL, filepath.Join(dep.Dir, "var", "repo"))
	}
	if err != nil {
		st.Close()
		return nil, nil, err
	}

	token := os.Getenv(dep.Config.GitHub.TokenEnv)
	if token == "" {
		st.Close()
		return nil, nil, fmt.Errorf("environment variable %s is not set", dep.Config.GitHub.TokenEnv)
	}

	runners := map[string]runner.Runner{}
	for name, rc := range dep.Config.Runners {
		switch name {
		case "opencode":
			runners[name] = runner.NewOpencode(rc.Command)
		case "claude":
			runners[name] = runner.NewClaude(rc.Command)
		default:
			st.Close()
			return nil, nil, fmt.Errorf("unknown runner %q (supported: opencode, claude)", name)
		}
	}
	return &Env{Dep: dep, Store: st, Repo: repo,
		GH: github.New(dep.Config.Repo.GitHub, token), Runners: runners}, func() { st.Close() }, nil
}

// agentOutcome carries a single agent's result out of the concurrent scan
// phase, including the runner name and model that actually answered (which
// may be the agent's fallback rather than its configured primary).
type agentOutcome struct {
	agent      config.ResolvedAgent
	report     *AgentReport
	runnerName string
	model      string
	err        error
}

// Run executes one scan for the given schedule group: it syncs GitHub
// verdicts, snapshots the repo, runs every matching agent (bounded by
// scan.max_parallel_agents), dedups and files findings, then runs each
// agent's retrospective. only, when non-empty, restricts execution to a
// single agent by name. It always returns the created run's ID, even on
// failure, so callers can report which run failed.
func Run(ctx context.Context, env *Env, group, scopeOverride, only string) (int64, error) {
	cfg := &env.Dep.Config
	sched, ok := cfg.Schedules[group]
	if !ok {
		return 0, fmt.Errorf("unknown schedule group %q", group)
	}
	scope := sched.Scope
	if scopeOverride != "" {
		scope = scopeOverride
	}
	runID, err := env.Store.CreateRun(group, scope)
	if err != nil {
		return 0, err
	}
	fail := func(err error) (int64, error) {
		env.Store.FinishRun(runID, "failed", err.Error())
		return runID, err
	}

	// Verdicts first, so this run's dedup and retro see the latest feedback.
	if err := SyncVerdicts(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels[0]); err != nil {
		fmt.Fprintf(os.Stderr, "verdict sync: %v (continuing)\n", err)
	}

	env.Store.SetRunState(runID, "recon")
	fetch := cfg.Repo.FetchEnabled()
	snap, err := env.Repo.Snapshot(ctx, cfg.Repo.BaseBranch, fetch)
	if err != nil {
		return fail(err)
	}
	defer snap.Remove()
	env.Store.SetRunCommit(runID, snap.SHA)

	var scopeFiles []string
	if scope == "diff" {
		last, err := env.Store.LastSuccessfulCommit(group)
		if err != nil {
			return fail(err)
		}
		if last == "" || last == snap.SHA {
			if last == snap.SHA {
				// Nothing changed since last scan: skip scanning and instead
				// use the run for maintenance (retry stranded filings, catch
				// up retrospectives, prune old runs).
				return maintenanceRun(ctx, env, runID, group)
			}
			scope = "full" // first run: no baseline
		} else if scopeFiles, err = env.Repo.ChangedFiles(ctx, last, snap.SHA); err != nil {
			return fail(err)
		}
	}

	env.Store.SetRunState(runID, "scanning")
	var agents []config.ResolvedAgent
	for _, a := range cfg.ResolvedAgents() {
		if a.Group == group && (only == "" || a.Name == only) {
			agents = append(agents, a)
		}
	}
	sem := make(chan struct{}, cfg.Scan.MaxParallelAgents)
	outcomes := make([]agentOutcome, len(agents))
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outcomes[i] = runAgent(ctx, env, runID, a, snap.Dir, scope, scopeFiles)
		}()
	}
	wg.Wait()

	env.Store.SetRunState(runID, "deduping")
	triage := &fallbackRunner{
		primary:       env.Runners[cfg.Triage.Runner],
		fallback:      env.Runners[cfg.Triage.FallbackRunner], // nil map lookup when unset
		fallbackModel: cfg.Triage.FallbackModel,
	}
	anyFailed := false
	for _, o := range outcomes {
		if o.err != nil {
			anyFailed = true
			continue
		}
		decisions, warnings, err := Dedup(ctx, env.Store, triage, cfg.Triage.Model, runID, o.agent.Name, o.report.Findings)
		if err != nil {
			anyFailed = true
			continue
		}
		for _, w := range warnings {
			env.Store.AppendRunWarning(runID, w)
		}
		env.Store.SetRunState(runID, "filing")
		if err := FileDecisions(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels,
			o.agent.Name, o.runnerName, o.model, runID, decisions); err != nil {
			anyFailed = true
		}
	}

	if err := RetryPendingFilings(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels); err != nil {
		fmt.Fprintf(os.Stderr, "retry pending filings: %v (run degrades to partial)\n", err)
		anyFailed = true
	}

	env.Store.SetRunState(runID, "retrospective")
	for _, o := range outcomes {
		notes := ""
		if o.report != nil {
			notes = o.report.Notes
		}
		profile, _ := os.ReadFile(filepath.Join(env.Dep.Dir, o.agent.ProfilePath))
		if err := Retrospective(ctx, triage, cfg.Triage.Model, env.Store, env.Dep.Dir,
			o.agent.Name, string(profile), notes, cfg.Skills.MaxBytes, cfg.Skills.GitCommit); err != nil {
			fmt.Fprintf(os.Stderr, "retrospective %s: %v (run degrades to partial)\n", o.agent.Name, err)
			anyFailed = true
		}
	}

	if days := cfg.Retention.FinishedRunDays; days > 0 {
		env.Store.PruneFinishedRuns(days)
	}
	state := "done"
	if anyFailed {
		state = "partial"
	}
	env.Store.FinishRun(runID, state, "")
	return runID, nil
}

// maintenanceRun handles a "quiet repo" run — one whose snapshot SHA matches
// the group's last successful commit, so there's nothing new to scan. Rather
// than a no-op, it uses the run to catch up on deferred work: verdict sync
// already ran earlier in Run(), so from here it retries any agent's findings
// still stranded in pending_file, runs the retrospective for every agent in
// the group that has retro-pending findings (an empty-notes retrospective,
// since there's no fresh scan to report notes from), and prunes old runs.
// No agent_runs rows are created — no agent actually ran. A RetryPendingFilings
// failure or any per-agent Retrospective failure degrades the run to
// "partial", matching Run()'s own anyFailed handling for the equivalent
// errors in the normal scan path. A ListRetroPending read failure for one
// agent is logged and skipped (that agent's retrospective just doesn't run
// this pass) without failing the run, and prune errors stay non-fatal.
func maintenanceRun(ctx context.Context, env *Env, runID int64, group string) (int64, error) {
	cfg := &env.Dep.Config
	anyFailed := false

	if err := RetryPendingFilings(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels); err != nil {
		fmt.Fprintf(os.Stderr, "maintenance retry pending filings: %v (run degrades to partial)\n", err)
		anyFailed = true
	}

	triage := &fallbackRunner{
		primary:       env.Runners[cfg.Triage.Runner],
		fallback:      env.Runners[cfg.Triage.FallbackRunner],
		fallbackModel: cfg.Triage.FallbackModel,
	}
	for _, a := range cfg.ResolvedAgents() {
		if a.Group != group {
			continue
		}
		pending, err := env.Store.ListRetroPending(a.Name)
		if err != nil {
			fmt.Fprintf(os.Stderr, "maintenance list retro-pending %s: %v (continuing)\n", a.Name, err)
			continue
		}
		if len(pending) == 0 {
			continue
		}
		profile, _ := os.ReadFile(filepath.Join(env.Dep.Dir, a.ProfilePath))
		if err := Retrospective(ctx, triage, cfg.Triage.Model, env.Store, env.Dep.Dir,
			a.Name, string(profile), "", cfg.Skills.MaxBytes, cfg.Skills.GitCommit); err != nil {
			fmt.Fprintf(os.Stderr, "maintenance retrospective %s: %v (run degrades to partial)\n", a.Name, err)
			anyFailed = true
		}
	}

	if days := cfg.Retention.FinishedRunDays; days > 0 {
		env.Store.PruneFinishedRuns(days)
	}
	state := "done"
	if anyFailed {
		state = "partial"
	}
	env.Store.FinishRun(runID, state, "")
	return runID, nil
}

// runAgent builds the scan prompt for a single agent, runs it (with fallback
// on primary runner failure), and persists the agent_run row. The row is
// created at the start with state "running" and the agent's planned primary
// model so a live agent_runs row exists for the duration of the call; it's
// finished with whichever model actually answered (or left at the planned
// model, via FinishAgentRun's empty-model convention, when nothing did).
func runAgent(ctx context.Context, env *Env, runID int64, a config.ResolvedAgent,
	snapDir, scope string, scopeFiles []string) agentOutcome {

	arID, err := env.Store.CreateAgentRun(runID, a.Name, a.Model)
	if err != nil {
		return agentOutcome{agent: a, err: err}
	}

	profile, err := os.ReadFile(filepath.Join(env.Dep.Dir, a.ProfilePath))
	if err != nil {
		env.Store.FinishAgentRun(arID, "failed", "", 0, "", err.Error(), "")
		return agentOutcome{agent: a, err: err}
	}
	skill := ""
	if b, err := os.ReadFile(filepath.Join(env.Dep.Dir, "skills", a.Name, "SKILL.md")); err == nil {
		skill = string(b)
	}
	prompt := BuildScanPrompt(PromptInput{Profile: string(profile), Skill: skill,
		Scope: scope, ScopeFiles: scopeFiles,
		MaxFindings: env.Dep.Config.Scan.MaxFindingsPerAgentPerRun})

	primary := env.Runners[a.Runner]
	fallback := env.Runners[a.FallbackRunner] // nil map lookup when unset
	report, raw, usedModel, usedFallback, runErr := askWithRetry(ctx, primary, a.Model,
		fallback, a.FallbackModel, prompt, a.Timeout, snapDir)

	if runErr != nil {
		env.Store.FinishAgentRun(arID, "failed", "", 0, "", runErr.Error(), raw)
		return agentOutcome{agent: a, err: runErr}
	}

	runnerName := a.Runner
	if usedFallback {
		runnerName = a.FallbackRunner
	}
	model := usedModel
	if model == "" {
		model = a.Model
	}

	env.Store.FinishAgentRun(arID, "done", model, len(report.Findings), report.Notes, "", raw)
	return agentOutcome{agent: a, report: report, runnerName: runnerName, model: model}
}

// askWithRetry runs prompt on primary. If primary.Run errors and a fallback
// runner is configured, it retries the SAME prompt once on the fallback with
// fallbackModel; a fallback success proceeds normally, both failing returns
// an error naming both attempts. Once a runner has produced output, an
// output-parse failure gets exactly one re-ask, executed on whichever runner
// produced that output (never crossing back to the other runner). It returns
// the parsed report, the raw output that parsed successfully, the model that
// produced it, and whether the fallback runner was the one that answered.
func askWithRetry(ctx context.Context, primary runner.Runner, primaryModel string,
	fallback runner.Runner, fallbackModel, prompt string, timeout time.Duration, workDir string,
) (*AgentReport, string, string, bool, error) {

	r, model, usedFallback, res, err := runWithFallback(ctx, primary, primaryModel, fallback, fallbackModel, prompt, timeout, workDir)
	if err != nil {
		return nil, "", "", usedFallback, err
	}
	report, perr := parseFromRaw(res.RawOutput)
	if perr == nil {
		return report, res.RawOutput, model, usedFallback, nil
	}
	retryPrompt := prompt + "\n\nYour previous output could not be parsed: " + perr.Error() +
		"\nAnswer again with ONLY the corrected JSON between the markers."
	res2, err2 := r.Run(ctx, runner.RunRequest{Prompt: retryPrompt, Model: model, WorkDir: workDir, Timeout: timeout})
	if err2 != nil {
		return nil, res.RawOutput, "", usedFallback, err2
	}
	report, perr = parseFromRaw(res2.RawOutput)
	if perr != nil {
		return nil, res2.RawOutput, "", usedFallback, perr
	}
	return report, res2.RawOutput, res2.Model, usedFallback, nil
}

// runWithFallback runs prompt on primary; on error, if fallback is non-nil,
// retries once on fallback with fallbackModel. It returns the runner that
// produced the successful result (so the parse-retry above can target the
// same one), the model requested of it, whether that was the fallback, and
// the result itself.
func runWithFallback(ctx context.Context, primary runner.Runner, primaryModel string,
	fallback runner.Runner, fallbackModel, prompt string, timeout time.Duration, workDir string,
) (runner.Runner, string, bool, runner.RunResult, error) {

	res, err := primary.Run(ctx, runner.RunRequest{Prompt: prompt, Model: primaryModel, WorkDir: workDir, Timeout: timeout})
	if err == nil {
		return primary, res.Model, false, res, nil
	}
	if fallback == nil {
		return nil, "", false, runner.RunResult{}, err
	}
	res2, err2 := fallback.Run(ctx, runner.RunRequest{Prompt: prompt, Model: fallbackModel, WorkDir: workDir, Timeout: timeout})
	if err2 != nil {
		return nil, "", true, runner.RunResult{}, fmt.Errorf("primary runner failed: %v; fallback runner failed: %v", err, err2)
	}
	return fallback, res2.Model, true, res2, nil
}

func parseFromRaw(raw string) (*AgentReport, error) {
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	return ParseReport(data)
}

// fallbackRunner wraps a primary runner.Runner with an optional fallback: on
// a primary Run() error it retries once on the fallback using fallbackModel
// in place of whatever model the caller requested. It lets Dedup and
// Retrospective benefit from runner fallback without changing their
// signatures (both just take a runner.Runner). fallback may be nil, which
// disables the retry.
type fallbackRunner struct {
	primary       runner.Runner
	fallback      runner.Runner
	fallbackModel string
}

func (f *fallbackRunner) Run(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
	res, err := f.primary.Run(ctx, req)
	if err == nil {
		return res, nil
	}
	if f.fallback == nil {
		return runner.RunResult{}, err
	}
	req2 := req
	req2.Model = f.fallbackModel
	res2, err2 := f.fallback.Run(ctx, req2)
	if err2 != nil {
		return runner.RunResult{}, fmt.Errorf("triage primary failed: %v; triage fallback failed: %v", err, err2)
	}
	return res2, nil
}
