package dash

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/store"
)

// Nav carries the chrome data every authenticated page needs: the CSRF
// token for the logout form, the scheduler's paused state for display, and
// any flash message queued by an operator action's redirect. Page
// view-models embed it so templates can reach .CSRFToken/.Paused/.Msg
// through Go's field promotion.
type Nav struct {
	CSRFToken string
	Paused    bool
	Msg       string
	Work      bool
}

// navFor builds Nav from the request's resolved session (set by
// Auth.Middleware), the scheduler's current state, and the ?msg= flash
// query param an operator-action redirect may carry.
func (s *Server) navFor(r *http.Request) Nav {
	var csrf string
	if sess := SessionFrom(r.Context()); sess != nil {
		csrf = sess.CSRFToken
	}
	var paused bool
	if s.sc != nil {
		paused = s.sc.Paused()
	}
	return Nav{CSRFToken: csrf, Paused: paused, Msg: r.URL.Query().Get("msg"),
		Work: s.dep.Config.WorkEnabled()}
}

// render executes the named page template. Errors during execution are
// swallowed (matching Auth.renderLogin): by the time ExecuteTemplate fails,
// part of the response may already be written, so there's no clean way to
// report a different status.
func (s *Server) render(w http.ResponseWriter, page string, data any) {
	tmpl, err := templates()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = tmpl.ExecuteTemplate(w, page, data)
}

// issueURL returns the GitHub issue URL for a filed finding, or "" if the
// finding has no issue number yet.
func (s *Server) issueURL(issueNumber int) string {
	if issueNumber <= 0 {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/issues/%d", s.dep.Config.Repo.GitHub, issueNumber)
}

// --- /  (runs list) ---

type runsView struct {
	Nav
	Runs   []store.RunRow
	Groups []string
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.st.ListRuns(100)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	groups := make([]string, 0, len(s.dep.Config.Schedules))
	for g := range s.dep.Config.Schedules {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	s.render(w, "runs.html", runsView{Nav: s.navFor(r), Runs: runs, Groups: groups})
}

// --- /jobs (work mode) ---

type jobRow struct {
	store.Job
	IssueURL string
	PRURL    string
}

type jobsView struct {
	Nav
	Jobs []jobRow
}

func (s *Server) handleJobs(w http.ResponseWriter, r *http.Request) {
	jobs, err := s.st.ListJobs()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rows := make([]jobRow, 0, len(jobs))
	for _, job := range jobs {
		rows = append(rows, jobRow{
			Job:      *job,
			IssueURL: s.issueURL(job.IssueNumber),
			PRURL:    job.PRURL,
		})
	}
	s.render(w, "jobs.html", jobsView{Nav: s.navFor(r), Jobs: rows})
}

// --- /runs/{id} ---

type findingRow struct {
	store.Finding
	IssueURL string
}

type runView struct {
	Nav
	Run       store.RunRow
	AgentRuns []store.AgentRunRow
	Findings  []findingRow
}

func (s *Server) handleRun(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	run, err := s.st.GetRun(id)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if run == nil {
		http.NotFound(w, r)
		return
	}
	agentRuns, err := s.st.ListAgentRunsByRun(id)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	// ListFindings has no "filed in this run" filter, so pull a broad
	// window and filter by FirstRunID in Go, per the task brief.
	all, err := s.st.ListFindings("", "", 200)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	var findings []findingRow
	for _, f := range all {
		if f.FirstRunID == id {
			findings = append(findings, findingRow{Finding: f, IssueURL: s.issueURL(f.IssueNumber)})
		}
	}
	s.render(w, "run.html", runView{Nav: s.navFor(r), Run: *run, AgentRuns: agentRuns, Findings: findings})
}

// --- /findings ---

type findingsView struct {
	Nav
	Findings     []findingRow
	StatusFilter string
	AgentFilter  string
	Agents       []string
	Statuses     []string
}

// findingStatuses lists every status a finding can be filtered by.
var findingStatuses = []string{"pending_file", "filed", "false_positive"}

func (s *Server) handleFindings(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	agent := r.URL.Query().Get("agent")
	found, err := s.st.ListFindings(status, agent, 200)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rows := make([]findingRow, 0, len(found))
	for _, f := range found {
		rows = append(rows, findingRow{Finding: f, IssueURL: s.issueURL(f.IssueNumber)})
	}
	agents := make([]string, 0, len(s.dep.Config.Agents))
	for _, a := range s.dep.Config.Agents {
		agents = append(agents, a.Name)
	}
	s.render(w, "findings.html", findingsView{
		Nav: s.navFor(r), Findings: rows, StatusFilter: status, AgentFilter: agent,
		Agents: agents, Statuses: findingStatuses,
	})
}

// --- /skills ---

type skillAgentRow struct {
	Agent string
	Count int
}

type skillsView struct {
	Nav
	Agents []skillAgentRow
}

func (s *Server) handleSkills(w http.ResponseWriter, r *http.Request) {
	agents, err := s.st.ListSkillAgents()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	rows := make([]skillAgentRow, 0, len(agents))
	for _, a := range agents {
		revs, err := s.st.ListSkillRevisions(a)
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		rows = append(rows, skillAgentRow{Agent: a, Count: len(revs)})
	}
	s.render(w, "skills.html", skillsView{Nav: s.navFor(r), Agents: rows})
}

// --- /skills/{agent} ---

type skillView struct {
	Nav
	Agent     string
	Latest    store.SkillRevision
	Revisions []store.SkillRevision
}

func (s *Server) handleSkill(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	revs, err := s.st.ListSkillRevisions(agent)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if len(revs) == 0 {
		http.NotFound(w, r)
		return
	}
	s.render(w, "skill.html", skillView{Nav: s.navFor(r), Agent: agent, Latest: revs[0], Revisions: revs})
}

// --- /config ---

// The /config page must never render the raw config.Config struct: some
// fields hold values that shouldn't reach the dashboard even though the
// daemon holds them in memory (repo.clone_url can embed credentials, e.g.
// https://x-access-token:<secret>@github.com/...) or are simply not
// meant for display (per-agent timeout/fallback overrides). configDTO is
// an explicit allowlist — every field the page shows is named here, so
// adding a field to config.Config never silently exposes it; it has to be
// added here on purpose. TestConfigPageOnlyExposesAllowlistedKeys pins the
// exact key set at every level as a regression guard.
type configDTO struct {
	Repo      configRepoDTO              `json:"repo"`
	GitHub    configGitHubDTO            `json:"github"`
	Runners   map[string]string          `json:"runners"`
	Defaults  configRunDefaultsDTO       `json:"defaults"`
	Triage    configTriageDTO            `json:"triage"`
	Agents    []configAgentDTO           `json:"agents"`
	Schedules map[string]config.Schedule `json:"schedules"`
	Scan      config.ScanConfig          `json:"scan"`
	Skills    config.SkillsConfig        `json:"skills"`
	Dashboard configDashboardDTO         `json:"dashboard"`
	Retention config.RetentionConfig     `json:"retention"`
}

type configRepoDTO struct {
	GitHub     string `json:"github"`
	Path       string `json:"path"`
	BaseBranch string `json:"base_branch"`
	Fetch      bool   `json:"fetch"`
}

type configGitHubDTO struct {
	TokenEnv            string   `json:"token_env"`
	IssueLabels         []string `json:"issue_labels"`
	SyncIntervalMinutes int      `json:"sync_interval_minutes"`
}

type configRunDefaultsDTO struct {
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	TimeoutMinutes int    `json:"timeout_minutes"`
	FallbackRunner string `json:"fallback_runner"`
	FallbackModel  string `json:"fallback_model"`
}

type configTriageDTO struct {
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	FallbackRunner string `json:"fallback_runner"`
	FallbackModel  string `json:"fallback_model"`
}

type configAgentDTO struct {
	Name    string `json:"name"`
	Profile string `json:"profile"`
	Group   string `json:"group"`
	Runner  string `json:"runner"`
	Model   string `json:"model"`
}

type configDashboardDTO struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Origin          string `json:"origin"`
	SessionTTLHours int    `json:"session_ttl_hours"`
	CookieSecure    bool   `json:"cookie_secure"`
}

// newConfigDTO copies only the allowlisted fields out of c.
func newConfigDTO(c config.Config) configDTO {
	runners := make(map[string]string, len(c.Runners))
	for name, r := range c.Runners {
		runners[name] = r.Command
	}
	agents := make([]configAgentDTO, 0, len(c.Agents))
	for _, a := range c.Agents {
		agents = append(agents, configAgentDTO{
			Name: a.Name, Profile: a.Profile, Group: a.ScheduleGroup, Runner: a.Runner, Model: a.Model,
		})
	}
	schedules := make(map[string]config.Schedule, len(c.Schedules))
	for name, s := range c.Schedules {
		schedules[name] = s
	}
	return configDTO{
		Repo: configRepoDTO{
			GitHub: c.Repo.GitHub, Path: c.Repo.Path, BaseBranch: c.Repo.BaseBranch, Fetch: c.Repo.FetchEnabled(),
		},
		GitHub: configGitHubDTO{
			TokenEnv: c.GitHub.TokenEnv, IssueLabels: c.GitHub.IssueLabels, SyncIntervalMinutes: c.GitHub.SyncIntervalMinutes,
		},
		Runners: runners,
		Defaults: configRunDefaultsDTO{
			Runner: c.Defaults.Runner, Model: c.Defaults.Model, TimeoutMinutes: c.Defaults.TimeoutMinutes,
			FallbackRunner: c.Defaults.FallbackRunner, FallbackModel: c.Defaults.FallbackModel,
		},
		Triage: configTriageDTO{
			Runner: c.Triage.Runner, Model: c.Triage.Model,
			FallbackRunner: c.Triage.FallbackRunner, FallbackModel: c.Triage.FallbackModel,
		},
		Agents:    agents,
		Schedules: schedules,
		Scan:      c.Scan,
		Skills:    c.Skills,
		Dashboard: configDashboardDTO{
			Host: c.Dashboard.Host, Port: c.Dashboard.Port, Origin: c.Dashboard.Origin,
			SessionTTLHours: c.Dashboard.SessionTTLHours, CookieSecure: c.Dashboard.CookieSecure,
		},
		Retention: c.Retention,
	}
}

type configView struct {
	Nav
	JSON string
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	b, err := json.MarshalIndent(newConfigDTO(s.dep.Config), "", "  ")
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, "config.html", configView{Nav: s.navFor(r), JSON: string(b)})
}

// --- /audit ---

type auditView struct {
	Nav
	Entries []store.AuditEntry
}

func (s *Server) handleAudit(w http.ResponseWriter, r *http.Request) {
	entries, err := s.st.ListAudit(200)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, "audit.html", auditView{Nav: s.navFor(r), Entries: entries})
}
