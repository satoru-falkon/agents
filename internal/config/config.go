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
	BaseBranch string `json:"base_branch"`
}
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
}
type Triage struct {
	Runner string `json:"runner"`
	Model  string `json:"model"`
}
type Agent struct {
	Name           string `json:"name"`
	Profile        string `json:"profile"`
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	ScheduleGroup  string `json:"schedule_group"`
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
	Name        string
	ProfilePath string
	Runner      string
	Model       string
	Group       string
	Timeout     time.Duration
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
	if c.Repo.BaseBranch == "" {
		c.Repo.BaseBranch = "main"
	}
	if c.Scan.MaxParallelAgents <= 0 {
		c.Scan.MaxParallelAgents = 3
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
	return nil
}

func (c *Config) ResolvedAgents() []ResolvedAgent {
	out := make([]ResolvedAgent, 0, len(c.Agents))
	for _, a := range c.Agents {
		r := ResolvedAgent{Name: a.Name, ProfilePath: a.Profile, Runner: a.Runner,
			Model: a.Model, Group: a.ScheduleGroup,
			Timeout: time.Duration(a.TimeoutMinutes) * time.Minute}
		if r.Runner == "" {
			r.Runner = c.Defaults.Runner
		}
		if r.Model == "" {
			r.Model = c.Defaults.Model
		}
		if r.Timeout == 0 {
			r.Timeout = time.Duration(c.Defaults.TimeoutMinutes) * time.Minute
		}
		out = append(out, r)
	}
	return out
}
