package dash

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/sched"
	"github.com/satoru-falkon/agents/internal/store"
)

// --- e2e fixture: a real scan.Env wired to a dash.Server, so /actions/scan
// can drive an actual (fake-runner) scan.Run end to end. Adapted from
// internal/sched/sched_test.go's newTestSched/e2eOrigin/writeE2EDeployment
// (unexported there, so mirrored rather than imported).

func actionsE2EOrigin(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "c1")
	return dir
}

func actionsE2EGH(t *testing.T) *github.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]string{{"name": "agent-scan"}})
	})
	mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
	})
	mux.HandleFunc("POST /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": 901})
	})
	mux.HandleFunc("GET /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]any{})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL))
}

// writeActionsE2EDeployment writes a minimal deployment dir (config.json,
// one agent's profile, an empty skills/ dir) with one schedule group,
// "regular".
func writeActionsE2EDeployment(t *testing.T, cloneURL string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agents", "security.md"), []byte("Review diffs.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := `{
  "repo": { "github": "acme/webapp", "clone_url": "` + cloneURL + `", "base_branch": "main" },
  "github": { "token_env": "AGENTS_GITHUB_TOKEN", "issue_labels": ["agent-scan"], "sync_interval_minutes": 15 },
  "runners": { "fake": { "command": "true" } },
  "defaults": { "runner": "fake", "model": "fake-model", "timeout_minutes": 5 },
  "triage": { "runner": "fake", "model": "fake-model" },
  "agents": [
    { "name": "security", "profile": "agents/security.md", "schedule_group": "regular" }
  ],
  "schedules": { "regular": { "cron": "0 6 * * *", "scope": "full" } },
  "scan": { "max_parallel_agents": 1, "max_findings_per_agent_per_run": 10 },
  "skills": { "git_commit": false, "max_bytes": 32768 },
  "dashboard": { "host": "127.0.0.1", "port": 0, "origin": "https://dash.example.com",
    "session_ttl_hours": 8, "cookie_secure": false },
  "retention": { "finished_run_days": 60 }
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newActionsTestServer builds a dash.Server backed by a real scan.Env (fake
// runner queued with one clean scan report, no findings, so the run reaches
// "done" quickly) and one admin ("alice") ready to log in.
func newActionsTestServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	origin := actionsE2EOrigin(t)
	dir := writeActionsE2EDeployment(t, origin)
	dep, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	repo, err := gitrepo.Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gh := actionsE2EGH(t)

	// Notes left empty: Retrospective only runs when there's retro-pending
	// feedback or notes to fold in, and the fake runner's queue holds only
	// this one scan report — a non-empty Notes would trigger a second
	// (unqueued) fake-runner call and degrade the run to "partial".
	report, _ := json.Marshal(scan.AgentReport{Findings: nil, Notes: ""})
	scanReport := "BEGIN_AGENTS_JSON\n" + string(report) + "\nEND_AGENTS_JSON"
	fakeRunner := &runner.Fake{Queue: []string{scanReport}}

	env := &scan.Env{Dep: dep, Store: st, Repo: repo, GH: gh, Runners: map[string]runner.Runner{"fake": fakeRunner}}
	sc := sched.New(env)

	hash, err := HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAdmin("alice", hash); err != nil {
		t.Fatal(err)
	}

	srv, err := New(st, dep, sc)
	if err != nil {
		t.Fatal(err)
	}
	return srv, st
}

// --- shared helpers ---

var csrfInputRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// loginSession logs alice in and returns her session cookie and CSRF token
// (scraped from the rendered runs page's logout form, same as a real
// browser would see it).
func loginSession(t *testing.T, srv *Server) (*http.Cookie, string) {
	t.Helper()
	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/")
	m := csrfInputRe.FindStringSubmatch(rec.Body.String())
	if m == nil {
		t.Fatalf("could not find csrf token in runs page: %s", rec.Body.String())
	}
	return cookie, m[1]
}

// postForm submits a POST with the given form values against srv, optionally
// with a session cookie attached (nil for none).
func postForm(srv *Server, cookie *http.Cookie, path string, values url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func lastAudit(t *testing.T, st *store.Store) store.AuditEntry {
	t.Helper()
	entries, err := st.ListAudit(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("no audit entries")
	}
	return entries[0]
}

// waitForRunFinished waits until at least one run row exists and has
// finished (finished_at set). Waiting for the full finish, rather than just
// the row's creation, keeps Trigger's background goroutine from outliving
// the test — otherwise it would still be mid-snapshot when t.Cleanup tears
// down the test's temp dirs and store out from under it.
func waitForRunFinished(t *testing.T, st *store.Store) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := st.ListRuns(10)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) >= 1 && runs[0].FinishedAt != "" {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no run finished within timeout")
}

// --- /actions/scan ---

func TestTriggerScanValidGroupAuditsAndCreatesRun(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	rec := postForm(srv, cookie, "/actions/scan", url.Values{"group": {"regular"}, "csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/?msg=scan+triggered" {
		t.Fatalf("Location = %q", loc)
	}

	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "scan_trigger" {
		t.Fatalf("audit entry = %+v, want admin=alice action=scan_trigger", entry)
	}
	if !strings.Contains(entry.Detail, "group=regular") {
		t.Fatalf("audit detail = %q, want it to mention group=regular", entry.Detail)
	}

	waitForRunFinished(t, st)
}

func TestTriggerScanUnknownGroup400(t *testing.T) {
	srv, _ := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	rec := postForm(srv, cookie, "/actions/scan", url.Values{"group": {"nonexistent"}, "csrf": {csrf}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// --- /actions/pause, /actions/resume, /actions/cancel ---

func TestPauseAuditsAndSetsFlag(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	rec := postForm(srv, cookie, "/actions/pause", url.Values{"csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "scheduler_pause" {
		t.Fatalf("audit entry = %+v, want admin=alice action=scheduler_pause", entry)
	}

	// Re-render the runs page and confirm the paused badge (driven by
	// Sched.Paused()) is now showing.
	rec2 := get(srv, cookie, "/")
	if !strings.Contains(rec2.Body.String(), "scheduler paused") {
		t.Fatalf("runs page missing paused badge: %s", rec2.Body.String())
	}
}

func TestResumeAuditsAndClearsFlag(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	postForm(srv, cookie, "/actions/pause", url.Values{"csrf": {csrf}})
	rec := postForm(srv, cookie, "/actions/resume", url.Values{"csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "scheduler_resume" {
		t.Fatalf("audit entry = %+v, want admin=alice action=scheduler_resume", entry)
	}

	rec2 := get(srv, cookie, "/")
	if strings.Contains(rec2.Body.String(), "scheduler paused") {
		t.Fatalf("runs page still shows paused badge after resume: %s", rec2.Body.String())
	}
}

func TestCancelAudits(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	rec := postForm(srv, cookie, "/actions/cancel", url.Values{"csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "scan_cancel" {
		t.Fatalf("audit entry = %+v, want admin=alice action=scan_cancel", entry)
	}
}

// --- /findings/{fp}/status ---

func TestFindingStatusChangePersistsAndAudits(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	runID, err := st.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}
	f := &store.Finding{Fingerprint: "fp-1", Agent: "security", Category: "injection",
		Title: "t", Severity: "high", FilesJSON: `["a.go"]`, Evidence: "e", Recommendation: "r"}
	if err := st.InsertFinding(f, runID); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/findings/fp-1/status", url.Values{"status": {"false_positive"}, "csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}

	got, err := st.GetFinding("fp-1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != "false_positive" || got.VerdictSource != "operator" {
		t.Fatalf("finding = %+v, want status=false_positive verdict_source=operator", got)
	}

	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "finding_status" {
		t.Fatalf("audit entry = %+v, want admin=alice action=finding_status", entry)
	}
}

func TestFindingStatusUnknownFingerprint404(t *testing.T) {
	srv, _ := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	rec := postForm(srv, cookie, "/findings/does-not-exist/status", url.Values{"status": {"filed"}, "csrf": {csrf}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

func TestFindingStatusRejectsOtherValues(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	runID, _ := st.CreateRun("regular", "diff")
	f := &store.Finding{Fingerprint: "fp-2", Agent: "security", Category: "injection",
		Title: "t", Severity: "high", FilesJSON: `["a.go"]`, Evidence: "e", Recommendation: "r"}
	if err := st.InsertFinding(f, runID); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/findings/fp-2/status", url.Values{"status": {"pending_file"}, "csrf": {csrf}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
	}
}

// --- /skills/{agent}/rollback ---

func TestSkillRollbackWritesFileRevisionAndRenders(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	if _, err := st.AddSkillRevision("security", "old content r1", "", "initial"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddSkillRevision("security", "newer content r2", "", "retrospective"); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/skills/security/rollback", url.Values{"revision": {"1"}, "csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303; body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/skills/security?msg=skill+rolled+back" {
		t.Fatalf("Location = %q", loc)
	}

	// The rolled-back file on disk must hold r1's content, not r2's.
	skillPath := filepath.Join(srv.dep.Dir, "skills", "security", "SKILL.md")
	b, err := os.ReadFile(skillPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "old content r1" {
		t.Fatalf("SKILL.md content = %q, want %q", string(b), "old content r1")
	}

	revs, err := st.ListSkillRevisions("security")
	if err != nil {
		t.Fatal(err)
	}
	if len(revs) != 3 || revs[0].Trigger != "rollback" || revs[0].Content != "old content r1" {
		t.Fatalf("revisions = %+v, want a new r3 rollback of r1's content", revs)
	}

	entry := lastAudit(t, st)
	if entry.Admin != "alice" || entry.Action != "skill_rollback" {
		t.Fatalf("audit entry = %+v, want admin=alice action=skill_rollback", entry)
	}

	// A second GET of the skill page must render the restored (r1) content
	// as the new latest revision.
	rec2 := get(srv, cookie, "/skills/security")
	if !strings.Contains(rec2.Body.String(), "old content r1") {
		t.Fatalf("skill page missing restored content: %s", rec2.Body.String())
	}
}

func TestSkillRollbackUnknownRevision404(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	if _, err := st.AddSkillRevision("security", "content", "", "initial"); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/skills/security/rollback", url.Values{"revision": {"99"}, "csrf": {csrf}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}
}

// TestSkillRollbackUnconfiguredAgent404 is the allowlist regression test:
// an {agent} URL segment that names no configured agent must 404 before
// ever reaching the filesystem, even if a skill_revisions row happens to
// exist under that name (e.g. a stray row from a since-removed agent).
func TestSkillRollbackUnconfiguredAgent404(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	// A revision row exists for "ghost-agent" even though it's not in
	// config.Agents — proves GetSkillRevision succeeding is not enough on
	// its own to authorize the rollback.
	if _, err := st.AddSkillRevision("ghost-agent", "should never reach disk", "", "initial"); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/skills/ghost-agent/rollback", url.Values{"revision": {"1"}, "csrf": {csrf}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
	}

	if _, err := os.Stat(filepath.Join(srv.dep.Dir, "skills", "ghost-agent")); !os.IsNotExist(err) {
		t.Fatalf("skills/ghost-agent must not exist, stat err = %v", err)
	}
}

// TestSkillRollbackPathTraversalAgent404 covers the literal path-traversal
// shape the review flagged: an {agent} segment containing "..". Go's
// http.ServeMux cleans "." / ".." out of the request path before routing
// (redirecting to the cleaned path), so this never even reaches our
// handler's allowlist check — but the end-to-end guarantee (no rollback,
// nothing written outside skills/) is what matters, so it's asserted here
// rather than assumed.
func TestSkillRollbackPathTraversalAgent404(t *testing.T) {
	srv, _ := newActionsTestServer(t)
	cookie, csrf := loginSession(t, srv)

	req := httptest.NewRequest(http.MethodPost, "/skills/../evil/rollback",
		strings.NewReader(url.Values{"revision": {"1"}, "csrf": {csrf}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code == http.StatusOK || rec.Code == http.StatusSeeOther {
		t.Fatalf("status = %d, want a rejection (404 or a redirect to cleaned path), not success; body=%s", rec.Code, rec.Body.String())
	}

	// Nothing must have been written outside the deployment's skills/ dir
	// (in particular, no SKILL.md sibling to the deployment dir itself).
	if _, err := os.Stat(filepath.Join(filepath.Dir(srv.dep.Dir), "evil")); !os.IsNotExist(err) {
		t.Fatalf("path traversal escaped the deployment dir, stat err = %v", err)
	}
}

// TestSkillRollbackGitCommitNonFatal exercises the git-commit path (Skills.
// GitCommit=true) against a deployment dir that is deliberately NOT a git
// repo, confirming the commit failure is swallowed (stderr only) rather than
// surfaced as a 500 — the rollback itself must still succeed.
func TestSkillRollbackGitCommitNonFatal(t *testing.T) {
	srv, st := newActionsTestServer(t)
	srv.dep.Config.Skills.GitCommit = true
	cookie, csrf := loginSession(t, srv)

	if _, err := st.AddSkillRevision("security", "content v1", "", "initial"); err != nil {
		t.Fatal(err)
	}

	rec := postForm(srv, cookie, "/skills/security/rollback", url.Values{"revision": {"1"}, "csrf": {csrf}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 even though the deployment dir isn't a git repo; body=%s", rec.Code, rec.Body.String())
	}
}

// --- CSRF: every action route must 403 without a valid token ---

func TestActionsRequireCSRF(t *testing.T) {
	srv, st := newActionsTestServer(t)
	cookie := loginCookie(t, srv)

	runID, _ := st.CreateRun("regular", "diff")
	f := &store.Finding{Fingerprint: "fp-csrf", Agent: "security", Category: "injection",
		Title: "t", Severity: "high", FilesJSON: `["a.go"]`, Evidence: "e", Recommendation: "r"}
	if err := st.InsertFinding(f, runID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AddSkillRevision("security", "content", "", "initial"); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		path   string
		values url.Values
	}{
		{"/actions/scan", url.Values{"group": {"regular"}}},
		{"/actions/pause", url.Values{}},
		{"/actions/resume", url.Values{}},
		{"/actions/cancel", url.Values{}},
		{"/findings/fp-csrf/status", url.Values{"status": {"filed"}}},
		{"/skills/security/rollback", url.Values{"revision": {"1"}}},
	}
	for _, c := range cases {
		t.Run(c.path, func(t *testing.T) {
			rec := postForm(srv, cookie, c.path, c.values) // no csrf field
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}
