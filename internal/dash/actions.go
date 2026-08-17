package dash

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/satoru-falkon/agents/internal/sched"
)

// Operator actions: trigger/pause/resume/cancel scans, toggle a finding's
// status, and roll back a skill revision. Every handler here runs behind
// Auth.Middleware (session required) and Auth.RequireCSRF (POST token
// required); every handler writes an audit row with the acting admin's
// username before redirecting back to a page with a `?msg=` flash, per the
// task brief's "auth + CSRF + 303 redirect + audit row" contract.

// adminUsername returns the acting admin's username from the request's
// resolved session, or "" if (unexpectedly) there is none — Middleware
// guarantees a session is present, but the empty fallback keeps AddAudit
// callers panic-free if that invariant is ever violated.
func adminUsername(r *http.Request) string {
	if sess := SessionFrom(r.Context()); sess != nil {
		return sess.Username
	}
	return ""
}

// agentConfigured reports whether agent names a configured agent. It must
// be checked before the {agent} URL segment is used for anything else —
// GetSkillRevision alone doesn't guarantee agent is real (a stray
// skill_revisions row for an unconfigured/removed agent, or simply an
// attacker-supplied value, would otherwise reach filepath.Join unchecked).
func (s *Server) agentConfigured(agent string) bool {
	for _, a := range s.dep.Config.Agents {
		if a.Name == agent {
			return true
		}
	}
	return false
}

// redirectWithMsg 303-redirects to path, attaching msg as the ?msg= flash
// query param the shared nav chrome renders (see Nav.Msg / navFor).
func redirectWithMsg(w http.ResponseWriter, r *http.Request, path, msg string) {
	target := path
	if msg != "" {
		target += "?msg=" + url.QueryEscape(msg)
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// --- POST /actions/scan ---

func (s *Server) handleTriggerScan(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	group := r.FormValue("group")
	scope := r.FormValue("scope")
	if _, ok := s.dep.Config.Schedules[group]; !ok {
		http.Error(w, "unknown schedule group", http.StatusBadRequest)
		return
	}
	if scope != "" && scope != "diff" && scope != "full" {
		http.Error(w, "scope must be diff, full, or empty", http.StatusBadRequest)
		return
	}

	admin := adminUsername(r)
	err := s.sc.Trigger(group, scope)
	detail := fmt.Sprintf("group=%s scope=%s", group, scope)
	if errors.Is(err, sched.ErrBusy) {
		detail += " result=busy"
	}
	_ = s.st.AddAudit(admin, "scan_trigger", detail)

	if errors.Is(err, sched.ErrBusy) {
		redirectWithMsg(w, r, "/", "a scan is already running")
		return
	}
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	redirectWithMsg(w, r, "/", "scan triggered")
}

// --- POST /actions/pause, POST /actions/resume ---

func (s *Server) handlePause(w http.ResponseWriter, r *http.Request) {
	s.handleSetPaused(w, r, true, "scheduler_pause", "scheduler paused")
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.handleSetPaused(w, r, false, "scheduler_resume", "scheduler resumed")
}

func (s *Server) handleSetPaused(w http.ResponseWriter, r *http.Request, paused bool, action, msg string) {
	if err := s.sc.SetPaused(paused); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	_ = s.st.AddAudit(adminUsername(r), action, "")
	redirectWithMsg(w, r, "/", msg)
}

// --- POST /actions/cancel ---

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	s.sc.CancelActive()
	_ = s.st.AddAudit(adminUsername(r), "scan_cancel", "")
	redirectWithMsg(w, r, "/", "cancel requested")
}

// --- POST /findings/{fp}/status ---

func (s *Server) handleFindingStatus(w http.ResponseWriter, r *http.Request) {
	fp := r.PathValue("fp")
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	status := r.FormValue("status")
	if status != "false_positive" && status != "filed" {
		http.Error(w, "status must be false_positive or filed", http.StatusBadRequest)
		return
	}

	f, err := s.st.GetFinding(fp)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if f == nil {
		http.NotFound(w, r)
		return
	}

	if err := s.st.SetFindingStatus(fp, status, "operator"); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	_ = s.st.AddAudit(adminUsername(r), "finding_status", fmt.Sprintf("fp=%s status=%s", fp, status))
	redirectWithMsg(w, r, "/findings", "finding updated")
}

// --- POST /skills/{agent}/rollback ---

func (s *Server) handleSkillRollback(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("agent")
	if !s.agentConfigured(agent) {
		http.NotFound(w, r)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	revision, err := strconv.Atoi(r.FormValue("revision"))
	if err != nil {
		http.Error(w, "revision must be an integer", http.StatusBadRequest)
		return
	}

	rev, err := s.st.GetSkillRevision(agent, revision)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if rev == nil {
		http.NotFound(w, r)
		return
	}

	// Write the store before the file: a DB failure here must not leave a
	// file on disk that no revision history agrees with. The opposite
	// failure (DB write succeeds, file write fails) is the benign
	// direction — the new revision row still records the rollback's
	// intent, and the next retrospective or rollback simply rewrites
	// SKILL.md from the store to match it.
	if _, err := s.st.AddSkillRevision(agent, rev.Content, "", "rollback"); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	skillPath := filepath.Join(s.dep.Dir, "skills", agent, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := os.WriteFile(skillPath, []byte(rev.Content), 0o644); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	if s.dep.Config.Skills.GitCommit {
		commitSkillRollback(r.Context(), s.dep.Dir, skillPath, agent, revision)
	}

	_ = s.st.AddAudit(adminUsername(r), "skill_rollback", fmt.Sprintf("agent=%s revision=%d", agent, revision))
	redirectWithMsg(w, r, "/skills/"+agent, "skill rolled back")
}

// commitSkillRollback stages and commits the rolled-back skill file under
// the engine's fixed git identity, mirroring scan.Retrospective's commit
// helper (internal/scan/retro.go). It is best-effort: a deployment dir that
// isn't a git repo (or any other git failure) is logged to stderr, not
// surfaced to the operator — the rollback itself already succeeded.
func commitSkillRollback(ctx context.Context, deploymentDir, skillPath, agent string, revision int) {
	rel, err := filepath.Rel(deploymentDir, skillPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "skill git rollback: rel path: %v\n", err)
		return
	}
	msg := fmt.Sprintf("agents: roll back %s skill to r%d", agent, revision)
	for _, args := range [][]string{
		{"-c", "user.name=agents", "-c", "user.email=agents@noreply.local", "add", "--", rel},
		{"-c", "user.name=agents", "-c", "user.email=agents@noreply.local", "commit", "-m", msg, "--", rel},
	} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = deploymentDir
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "skill git rollback %v: %v: %s\n", args, err, out)
			return
		}
	}
}
