package dash

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/satoru-falkon/agents/internal/store"
)

// Nav carries the chrome data every authenticated page needs: the CSRF
// token for the logout form, and the scheduler's paused state for display.
// Page view-models embed it so templates can reach .CSRFToken/.Paused
// through Go's field promotion.
type Nav struct {
	CSRFToken string
	Paused    bool
}

// navFor builds Nav from the request's resolved session (set by
// Auth.Middleware) and the scheduler's current state.
func (s *Server) navFor(r *http.Request) Nav {
	var csrf string
	if sess := SessionFrom(r.Context()); sess != nil {
		csrf = sess.CSRFToken
	}
	var paused bool
	if s.sc != nil {
		paused = s.sc.Paused()
	}
	return Nav{CSRFToken: csrf, Paused: paused}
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
	Runs []store.RunRow
}

func (s *Server) handleRuns(w http.ResponseWriter, r *http.Request) {
	runs, err := s.st.ListRuns(100)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.render(w, "runs.html", runsView{Nav: s.navFor(r), Runs: runs})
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

type configView struct {
	Nav
	JSON string
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	// Config never holds a secret's value, only the env var NAME
	// (GitHub.TokenEnv) that the daemon reads it from at startup — so a
	// plain marshal of the config can never leak a token value.
	b, err := json.MarshalIndent(s.dep.Config, "", "  ")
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
