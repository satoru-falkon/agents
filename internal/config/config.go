package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
)

type Deployment struct {
	Dir    string
	Config Config
}

type Config struct {
	Repo      RepoConfig           `json:"repo"`
	GitHub    GitHubConfig         `json:"github"`
	Runners   map[string]RunnerCmd `json:"runners"`
	Defaults  Defaults             `json:"defaults"`
	Triage    Triage               `json:"triage"`
	Agents    []Agent              `json:"agents"`
	Schedules map[string]Schedule  `json:"schedules"`
	Scan      ScanConfig           `json:"scan"`
	Skills    SkillsConfig         `json:"skills"`
	Dashboard DashboardConfig      `json:"dashboard"`
	Retention RetentionConfig      `json:"retention"`
	Modes     ModesConfig          `json:"modes"`
}

// ModesConfig selects which workflows a deployment runs. Scan is enabled by
// the presence of agents; work is enabled explicitly here.
type ModesConfig struct {
	Work *WorkConfig `json:"work,omitempty"`
}

// WorkConfig turns a labeled GitHub issue into a branch, an implementation,
// validation evidence, and a draft pull request.
type WorkConfig struct {
	Enabled              bool                 `json:"enabled"`
	QueueLabel           string               `json:"queue_label"`
	InProgressLabel      string               `json:"in_progress_label"`
	NeedsInfoLabel       string               `json:"needs_info_label"`
	BlockedLabel         string               `json:"blocked_label"`
	PollMinutes          int                  `json:"poll_minutes"`
	BranchPrefix         string               `json:"branch_prefix"`
	WorktreeDir          string               `json:"worktree_dir"`
	BaseBranch           string               `json:"base_branch"`
	ValidationCommands   []string             `json:"validation_commands"`
	Attribution          string               `json:"attribution"`
	GitUserName          string               `json:"git_user_name"`
	GitUserEmail         string               `json:"git_user_email"`
	Profiles             []WorkProfile        `json:"profiles"`
	DraftPR              bool                 `json:"draft_pr"`
	MaxAttempts          int                  `json:"max_attempts"`
	TimeoutMinutes       int                  `json:"timeout_minutes"`
	ValidationTimeoutMin int                  `json:"validation_timeout_minutes"`
	PlanMaxBytes         int                  `json:"plan_max_bytes"`
	PlanMaxLines         int                  `json:"plan_max_lines"`
	ReviewTimeoutMinutes int                  `json:"review_timeout_minutes"`
	PlanReviewProfiles   int                  `json:"plan_review_profiles"`
	ChangeReviewProfiles int                  `json:"change_review_profiles"`
	SkipChangeReview     bool                 `json:"skip_change_review"`
	ForceReviewLabels    []string             `json:"force_change_review_labels,omitempty"`
	RequireGateReceipt   bool                 `json:"require_gate_receipt"`
	RetrySpawnFailures   *bool                `json:"retry_spawn_failures,omitempty"`
	RunPlanValidation    *bool                `json:"run_plan_validation,omitempty"`
	LimitCooldownMinutes int                  `json:"limit_cooldown_minutes"`
	Models               map[string]string    `json:"models,omitempty"`
	ModelFallbacks       map[string]string    `json:"model_fallbacks,omitempty"`
	Escalation           *EscalationConfig    `json:"escalation,omitempty"`
	Retrospective        *RetrospectiveConfig `json:"retrospective,omitempty"`
	FollowUps            *FollowUpConfig      `json:"follow_ups,omitempty"`
}

// FollowUpConfig lets publishing open one review-follow-up issue per deferred
// review finding. Off by default: a deployment that cannot write issues, or
// that prefers to triage the PR body itself, keeps the findings in the body.
type FollowUpConfig struct {
	Enabled bool   `json:"enabled"`
	Label   string `json:"label"`
	Max     int    `json:"max"`
}

// EscalationConfig selects a stronger planning/review model only when the
// first DeepSeek plan is beyond the simple-ticket budget.
type EscalationConfig struct {
	Enabled       bool   `json:"enabled"`
	PlanningModel string `json:"planning_model"`
	ReviewModel   string `json:"review_model"`
	PlanBytes     int    `json:"plan_bytes"`
	Criteria      int    `json:"criteria"`
	Files         int    `json:"files"`
}

// RetrospectiveConfig lets the worker evaluate one run and file a small
// number of improvement issues. It is opt-in per deployment.
type RetrospectiveConfig struct {
	Enabled        bool   `json:"enabled"`
	Label          string `json:"label"`
	MaxIssues      int    `json:"max_issues"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	Prompt         string `json:"prompt,omitempty"`
}

// WorkProfile is a deployment-owned reviewer/worker profile. Phases are
// triage, plan_review, and risk_review. When is empty for an always-on
// profile; otherwise every entry is a regular expression tested against the
// issue title, body, acceptance criteria, and plan.
type WorkProfile struct {
	ID     string   `json:"id"`
	File   string   `json:"file"`
	Phases []string `json:"phases"`
	When   []string `json:"when,omitempty"`
}

type RepoConfig struct {
	GitHub     string `json:"github"`
	CloneURL   string `json:"clone_url"`
	Path       string `json:"path"`
	BaseBranch string `json:"base_branch"`
	Fetch      *bool  `json:"fetch"`
}

// FetchEnabled reports whether the engine should fetch from origin before
// snapshotting. Absent (nil) defaults to true.
func (r RepoConfig) FetchEnabled() bool { return r.Fetch == nil || *r.Fetch }

type GitHubConfig struct {
	TokenEnv            string   `json:"token_env"`
	IssueLabels         []string `json:"issue_labels"`
	SyncIntervalMinutes int      `json:"sync_interval_minutes"`
}
type RunnerCmd struct {
	Command string `json:"command"`
}
type Defaults struct {
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	FallbackRunner string `json:"fallback_runner"`
	FallbackModel  string `json:"fallback_model"`
}
type Triage struct {
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	FallbackRunner string `json:"fallback_runner"`
	FallbackModel  string `json:"fallback_model"`
}
type Agent struct {
	Name           string `json:"name"`
	Profile        string `json:"profile"`
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	ScheduleGroup  string `json:"schedule_group"`
	FallbackRunner string `json:"fallback_runner"`
	FallbackModel  string `json:"fallback_model"`
}
type Schedule struct {
	Cron  string `json:"cron"`
	Scope string `json:"scope"`
}
type ScanConfig struct {
	MaxParallelAgents         int `json:"max_parallel_agents"`
	MaxFindingsPerAgentPerRun int `json:"max_findings_per_agent_per_run"`
}
type SkillsConfig struct {
	GitCommit bool `json:"git_commit"`
	MaxBytes  int  `json:"max_bytes"`
}
type DashboardConfig struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Origin          string `json:"origin"`
	SessionTTLHours int    `json:"session_ttl_hours"`
	CookieSecure    bool   `json:"cookie_secure"`
}
type RetentionConfig struct {
	FinishedRunDays int `json:"finished_run_days"`
}

type ResolvedAgent struct {
	Name           string
	ProfilePath    string
	Runner         string
	Model          string
	Group          string
	Timeout        time.Duration
	FallbackRunner string
	FallbackModel  string
}

var nameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var repoRe = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

func Load(dir string) (*Deployment, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if err := c.Validate(dir); err != nil {
		return nil, err
	}
	return &Deployment{Dir: dir, Config: c}, nil
}

func (c *Config) Validate(dir string) error {
	if !repoRe.MatchString(c.Repo.GitHub) {
		return fmt.Errorf("repo.github must be owner/name, got %q", c.Repo.GitHub)
	}
	if c.Repo.Path == "" && c.Repo.CloneURL == "" {
		return fmt.Errorf("repo.path or repo.clone_url must be set")
	}
	if c.Repo.BaseBranch == "" {
		c.Repo.BaseBranch = "main"
	}
	if c.Scan.MaxParallelAgents <= 0 {
		c.Scan.MaxParallelAgents = 3
	}
	if c.Scan.MaxFindingsPerAgentPerRun <= 0 {
		c.Scan.MaxFindingsPerAgentPerRun = 10
	}
	if c.Skills.MaxBytes <= 0 {
		c.Skills.MaxBytes = 32768
	}
	if c.Defaults.TimeoutMinutes <= 0 {
		c.Defaults.TimeoutMinutes = 20
	}
	if c.GitHub.SyncIntervalMinutes <= 0 {
		c.GitHub.SyncIntervalMinutes = 15
	}
	// Dashboard defaults. Host and SessionTTLHours are defaulted
	// unconditionally, even for scan-only deployments that never call
	// `agents serve`, since Validate is shared by every entrypoint and a
	// zero SessionTTLHours would otherwise mean a login session that
	// expires the instant it's created (an infinite login loop) the moment
	// someone does run serve against this config. Port and Origin default
	// off of each other: an unset Port becomes the well-known dashboard
	// port, and an unset Origin is derived from Host/Port so a scan-only
	// config that never mentions "dashboard" still loads with a coherent
	// one.
	if c.Dashboard.Host == "" {
		c.Dashboard.Host = "127.0.0.1"
	}
	if c.Dashboard.SessionTTLHours <= 0 {
		c.Dashboard.SessionTTLHours = 24
	}
	if c.Dashboard.Port == 0 {
		c.Dashboard.Port = 46180
	}
	if c.Dashboard.Origin == "" {
		// Always 127.0.0.1, not c.Dashboard.Host: Host may be "0.0.0.0" (bind
		// all interfaces, e.g. inside a container), which is not an address a
		// browser can be pointed at. Origin needs a browsable default, so it
		// always falls back to loopback regardless of what Host is bound to;
		// anyone exposing the dashboard externally sets Origin explicitly.
		c.Dashboard.Origin = fmt.Sprintf("http://127.0.0.1:%d", c.Dashboard.Port)
	}
	if len(c.Agents) == 0 && !c.WorkEnabled() {
		return fmt.Errorf("nothing to do: configure scan agents or modes.work")
	}
	if len(c.Agents) > 0 {
		if len(c.GitHub.IssueLabels) == 0 {
			return fmt.Errorf("github.issue_labels: at least one label required")
		}
		seen := map[string]bool{}
		for _, a := range c.Agents {
			if !nameRe.MatchString(a.Name) {
				return fmt.Errorf("agent name %q must be kebab-case", a.Name)
			}
			if seen[a.Name] {
				return fmt.Errorf("duplicate agent name %q", a.Name)
			}
			seen[a.Name] = true
			if _, err := os.Stat(filepath.Join(dir, a.Profile)); err != nil {
				return fmt.Errorf("agent %q: profile %q: %w", a.Name, a.Profile, err)
			}
			if _, ok := c.Schedules[a.ScheduleGroup]; !ok {
				return fmt.Errorf("agent %q: unknown schedule_group %q", a.Name, a.ScheduleGroup)
			}
			r := a.Runner
			if r == "" {
				r = c.Defaults.Runner
			}
			if _, ok := c.Runners[r]; !ok {
				return fmt.Errorf("agent %q: unknown runner %q", a.Name, r)
			}
			fr := a.FallbackRunner
			if fr == "" {
				fr = c.Defaults.FallbackRunner
			}
			fm := a.FallbackModel
			if fm == "" {
				fm = c.Defaults.FallbackModel
			}
			if err := c.checkFallback(fmt.Sprintf("agent %q", a.Name), fr, fm); err != nil {
				return err
			}
		}
		if _, ok := c.Runners[c.Triage.Runner]; !ok {
			return fmt.Errorf("triage: unknown runner %q", c.Triage.Runner)
		}
		if err := c.checkFallback("triage", c.Triage.FallbackRunner, c.Triage.FallbackModel); err != nil {
			return err
		}
	}
	for name, s := range c.Schedules {
		if _, err := cron.ParseStandard(s.Cron); err != nil {
			return fmt.Errorf("schedule %q: bad cron %q: %w", name, s.Cron, err)
		}
		if s.Scope != "diff" && s.Scope != "full" {
			return fmt.Errorf("schedule %q: scope must be diff or full", name)
		}
	}
	if err := c.validateWork(dir); err != nil {
		return err
	}
	if err := c.checkFallback("defaults", c.Defaults.FallbackRunner, c.Defaults.FallbackModel); err != nil {
		return err
	}
	return nil
}

// ScanEnabled reports whether any read-only scan agents are configured.
func (c *Config) ScanEnabled() bool { return len(c.Agents) > 0 }

// WorkEnabled reports whether the issue worker mode is configured.
func (c *Config) WorkEnabled() bool { return c.Modes.Work != nil && c.Modes.Work.Enabled }

// Work returns the work-mode configuration with defaults applied. Validate
// must have run first.
func (c *Config) Work() *WorkConfig { return c.Modes.Work }

var workPhases = map[string]bool{"triage": true, "plan_review": true, "risk_review": true}

func (c *Config) validateWork(dir string) error {
	w := c.Modes.Work
	if w == nil || !w.Enabled {
		return nil
	}
	if w.BaseBranch == "" {
		w.BaseBranch = c.Repo.BaseBranch
	}
	if w.QueueLabel == "" {
		w.QueueLabel = "agent:ready"
	}
	if w.InProgressLabel == "" {
		w.InProgressLabel = "agent:in-progress"
	}
	if w.NeedsInfoLabel == "" {
		w.NeedsInfoLabel = "agent:needs-human"
	}
	if w.BlockedLabel == "" {
		w.BlockedLabel = "agent:blocked"
	}
	if w.PollMinutes <= 0 {
		w.PollMinutes = 5
	}
	if w.BranchPrefix == "" {
		w.BranchPrefix = "agent/issue-"
	}
	if w.WorktreeDir == "" {
		w.WorktreeDir = "var/worktrees"
	}
	if w.Attribution == "" {
		w.Attribution = "the agents issue worker"
	}
	if w.GitUserName == "" {
		w.GitUserName = "agents"
	}
	if w.GitUserEmail == "" {
		w.GitUserEmail = "agents@localhost"
	}
	if w.MaxAttempts <= 0 {
		w.MaxAttempts = 2
	}
	if w.TimeoutMinutes <= 0 {
		w.TimeoutMinutes = c.Defaults.TimeoutMinutes
	}
	if w.ValidationTimeoutMin <= 0 {
		w.ValidationTimeoutMin = 90
	}
	if w.PlanMaxBytes <= 0 {
		w.PlanMaxBytes = 32768
	}
	if w.PlanMaxLines <= 0 {
		w.PlanMaxLines = 120
	}
	if w.LimitCooldownMinutes <= 0 {
		w.LimitCooldownMinutes = 300
	}
	if esc := w.Escalation; esc != nil && esc.Enabled {
		if strings.TrimSpace(esc.PlanningModel) == "" {
			return fmt.Errorf("modes.work.escalation.planning_model is required")
		}
		if esc.ReviewModel == "" {
			esc.ReviewModel = esc.PlanningModel
		}
		if esc.PlanBytes <= 0 {
			esc.PlanBytes = 12000
		}
		if esc.Criteria <= 0 {
			esc.Criteria = 6
		}
		if esc.Files <= 0 {
			esc.Files = 8
		}
	}
	if w.ReviewTimeoutMinutes <= 0 {
		w.ReviewTimeoutMinutes = 20
	}
	if w.PlanReviewProfiles <= 0 {
		w.PlanReviewProfiles = 3
	}
	if w.ChangeReviewProfiles == 0 {
		w.ChangeReviewProfiles = 1
	}
	if w.RetrySpawnFailures == nil {
		enabled := true
		w.RetrySpawnFailures = &enabled
	}
	if w.RunPlanValidation == nil {
		enabled := true
		w.RunPlanValidation = &enabled
	}
	if f := w.FollowUps; f != nil && f.Enabled {
		if f.Label == "" {
			f.Label = "review-follow-up"
		}
		if f.Max <= 0 {
			f.Max = 5
		}
	}
	allowedModels := map[string]bool{
		"triage": true, "planning": true, "review": true,
		"implementation": true, "retrospective": true,
	}
	for stage, model := range w.Models {
		if !allowedModels[stage] {
			return fmt.Errorf("modes.work.models: unknown stage %q", stage)
		}
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("modes.work.models.%s: model is empty", stage)
		}
	}
	for stage, model := range w.ModelFallbacks {
		if !allowedModels[stage] {
			return fmt.Errorf("modes.work.model_fallbacks: unknown stage %q", stage)
		}
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("modes.work.model_fallbacks.%s: model is empty", stage)
		}
	}
	if r := w.Retrospective; r != nil && r.Enabled {
		if r.Label == "" {
			r.Label = "agent-improvement"
		}
		if r.MaxIssues <= 0 {
			r.MaxIssues = 2
		}
		if r.TimeoutMinutes <= 0 {
			r.TimeoutMinutes = 10
		}
		if r.Prompt != "" {
			if _, err := os.Stat(filepath.Join(dir, r.Prompt)); err != nil {
				return fmt.Errorf("modes.work.retrospective.prompt %q: %w", r.Prompt, err)
			}
		}
	}
	if len(w.ValidationCommands) == 0 {
		return fmt.Errorf("modes.work.validation_commands: at least one command required")
	}
	for i, command := range w.ValidationCommands {
		if strings.TrimSpace(command) == "" {
			return fmt.Errorf("modes.work.validation_commands[%d] is empty", i)
		}
	}
	if _, ok := c.Runners[c.Defaults.Runner]; !ok {
		return fmt.Errorf("defaults: unknown runner %q", c.Defaults.Runner)
	}
	if c.Defaults.Model == "" {
		return fmt.Errorf("defaults.model is required for work mode")
	}
	seen := map[string]bool{}
	triage := 0
	for _, p := range w.Profiles {
		if !nameRe.MatchString(p.ID) {
			return fmt.Errorf("work profile id %q must be kebab-case", p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("duplicate work profile id %q", p.ID)
		}
		seen[p.ID] = true
		if _, err := os.Stat(filepath.Join(dir, p.File)); err != nil {
			return fmt.Errorf("work profile %q: file %q: %w", p.ID, p.File, err)
		}
		if len(p.Phases) == 0 {
			return fmt.Errorf("work profile %q: at least one phase required", p.ID)
		}
		for _, phase := range p.Phases {
			if !workPhases[phase] {
				return fmt.Errorf("work profile %q: unknown phase %q", p.ID, phase)
			}
			if phase == "triage" {
				triage++
			}
		}
		for _, pattern := range p.When {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("work profile %q: bad when regex %q: %w", p.ID, pattern, err)
			}
		}
	}
	if triage == 0 {
		return fmt.Errorf("modes.work.profiles: at least one triage profile required")
	}
	return nil
}

// checkFallback validates a resolved fallback_runner/fallback_model pair for
// the given context (e.g. "defaults", "triage", or `agent "name"`). An empty
// fallback_runner means no fallback is configured, which is always valid.
func (c *Config) checkFallback(context, runner, model string) error {
	if runner == "" {
		return nil
	}
	if _, ok := c.Runners[runner]; !ok {
		return fmt.Errorf("%s: unknown fallback_runner %q", context, runner)
	}
	if model == "" {
		return fmt.Errorf("%s: fallback_runner %q set but fallback_model missing", context, runner)
	}
	return nil
}

func (c *Config) ResolvedAgents() []ResolvedAgent {
	out := make([]ResolvedAgent, 0, len(c.Agents))
	for _, a := range c.Agents {
		r := ResolvedAgent{Name: a.Name, ProfilePath: a.Profile, Runner: a.Runner,
			Model: a.Model, Group: a.ScheduleGroup,
			Timeout:        time.Duration(a.TimeoutMinutes) * time.Minute,
			FallbackRunner: a.FallbackRunner, FallbackModel: a.FallbackModel}
		if r.Runner == "" {
			r.Runner = c.Defaults.Runner
		}
		if r.Model == "" {
			r.Model = c.Defaults.Model
		}
		if r.Timeout == 0 {
			r.Timeout = time.Duration(c.Defaults.TimeoutMinutes) * time.Minute
		}
		if r.FallbackRunner == "" {
			r.FallbackRunner = c.Defaults.FallbackRunner
		}
		if r.FallbackModel == "" {
			r.FallbackModel = c.Defaults.FallbackModel
		}
		out = append(out, r)
	}
	return out
}
