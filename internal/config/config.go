package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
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
	if len(c.GitHub.IssueLabels) == 0 {
		return fmt.Errorf("github.issue_labels: at least one label required")
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("agents: at least one agent required")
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
	for name, s := range c.Schedules {
		if _, err := cron.ParseStandard(s.Cron); err != nil {
			return fmt.Errorf("schedule %q: bad cron %q: %w", name, s.Cron, err)
		}
		if s.Scope != "diff" && s.Scope != "full" {
			return fmt.Errorf("schedule %q: scope must be diff or full", name)
		}
	}
	if _, ok := c.Runners[c.Triage.Runner]; !ok {
		return fmt.Errorf("triage: unknown runner %q", c.Triage.Runner)
	}
	if err := c.checkFallback("defaults", c.Defaults.FallbackRunner, c.Defaults.FallbackModel); err != nil {
		return err
	}
	if err := c.checkFallback("triage", c.Triage.FallbackRunner, c.Triage.FallbackModel); err != nil {
		return err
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
