package dash

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/sched"
	"github.com/satoru-falkon/agents/internal/store"
)

// testDeployment builds a minimal, valid-shaped Deployment for view tests.
// It never touches disk beyond the caller's temp store.
func testDeployment(t *testing.T) *config.Deployment {
	t.Helper()
	return &config.Deployment{
		Dir: t.TempDir(),
		Config: config.Config{
			Repo:   config.RepoConfig{GitHub: "acme/webapp"},
			GitHub: config.GitHubConfig{TokenEnv: "AGENTS_TEST_TOKEN", IssueLabels: []string{"agent-scan"}},
			Agents: []config.Agent{{Name: "security", ScheduleGroup: "regular"}},
			Dashboard: config.DashboardConfig{
				Host: "127.0.0.1", Port: 0, Origin: "https://dash.example.com",
				SessionTTLHours: 8, CookieSecure: false,
			},
		},
	}
}

// newTestDashServer builds a Server with one admin ("alice") ready to log
// in, and returns the store so callers can seed rows directly.
func newTestDashServer(t *testing.T, dep *config.Deployment) (*Server, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "agents.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, err := HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAdmin("alice", hash); err != nil {
		t.Fatal(err)
	}
	sc := sched.New(&scan.Env{Dep: dep, Store: st})
	srv, err := New(st, dep, sc)
	if err != nil {
		t.Fatal(err)
	}
	return srv, st
}

func loginCookie(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	form := strings.NewReader("username=alice&password=" + testPassword)
	req := httptest.NewRequest(http.MethodPost, "/login", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName {
			return c
		}
	}
	t.Fatal("login did not set a session cookie")
	return nil
}

func get(srv *Server, cookie *http.Cookie, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

func TestRunsListShowsSeededRun(t *testing.T) {
	dep := testDeployment(t)
	srv, st := newTestDashServer(t, dep)
	id, err := st.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(id, "done", ""); err != nil {
		t.Fatal(err)
	}

	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "regular") {
		t.Fatalf("body missing run group %q: %s", "regular", body)
	}
	if !strings.Contains(body, "done") {
		t.Fatalf("body missing run state %q: %s", "done", body)
	}
}

func TestRunDetailShowsAgentAndModel(t *testing.T) {
	dep := testDeployment(t)
	srv, st := newTestDashServer(t, dep)
	runID, err := st.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}
	agentRunID, err := st.CreateAgentRun(runID, "security", "provider/strong-model")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.FinishAgentRun(agentRunID, "done", "provider/strong-model", 0, "all clear", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(runID, "done", ""); err != nil {
		t.Fatal(err)
	}

	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/runs/1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "security") {
		t.Fatalf("body missing agent name: %s", body)
	}
	if !strings.Contains(body, "provider/strong-model") {
		t.Fatalf("body missing model: %s", body)
	}
}

func TestFindingsFilterByStatus(t *testing.T) {
	dep := testDeployment(t)
	srv, st := newTestDashServer(t, dep)
	runID, err := st.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}

	filed := &store.Finding{Fingerprint: "fp-filed", Agent: "security", Category: "injection",
		Title: "Filed Finding Title", Severity: "high", FilesJSON: `["main.go"]`, Evidence: "e", Recommendation: "r"}
	if err := st.InsertFinding(filed, runID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFindingIssue("fp-filed", 42); err != nil {
		t.Fatal(err)
	}

	fp := &store.Finding{Fingerprint: "fp-fp", Agent: "security", Category: "injection",
		Title: "False Positive Finding Title", Severity: "low", FilesJSON: `["main.go"]`, Evidence: "e", Recommendation: "r"}
	if err := st.InsertFinding(fp, runID); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFindingStatus("fp-fp", "false_positive", "operator"); err != nil {
		t.Fatal(err)
	}

	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/findings?status=filed")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Filed Finding Title") {
		t.Fatalf("body missing filed finding: %s", body)
	}
	if strings.Contains(body, "False Positive Finding Title") {
		t.Fatalf("body must not contain the false_positive finding: %s", body)
	}
	if !strings.Contains(body, "acme/webapp/issues/42") {
		t.Fatalf("body missing GitHub issue link: %s", body)
	}
}

func TestSkillsPageShowsAgentContent(t *testing.T) {
	dep := testDeployment(t)
	srv, st := newTestDashServer(t, dep)
	if _, err := st.AddSkillRevision("security", "Review every diff for injection flaws.", "", "initial"); err != nil {
		t.Fatal(err)
	}

	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/skills/security")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Review every diff for injection flaws.") {
		t.Fatalf("body missing skill content: %s", rec.Body.String())
	}
}

func TestConfigPageShowsTokenEnvNameNotValue(t *testing.T) {
	t.Setenv("AGENTS_TEST_TOKEN", "sekret-value")
	dep := testDeployment(t)
	srv, _ := newTestDashServer(t, dep)

	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	// The JSON is rendered inside <pre>{{.JSON}}</pre>, so html/template
	// escapes its quotes to &#34; — check for the field name without them.
	if !strings.Contains(body, "token_env") {
		t.Fatalf("body missing token_env field name: %s", body)
	}
	if !strings.Contains(body, "AGENTS_TEST_TOKEN") {
		t.Fatalf("body missing token env NAME: %s", body)
	}
	if strings.Contains(body, "sekret-value") {
		t.Fatal("body leaked the planted env VALUE")
	}
}

// extractConfigJSON pulls the JSON text out of the <pre class="config-json">
// block and HTML-unescapes it (html/template escapes the quotes to &#34;
// when rendering into a <pre>).
func extractConfigJSON(t *testing.T, body string) string {
	t.Helper()
	const open = `<pre class="config-json">`
	start := strings.Index(body, open)
	if start < 0 {
		t.Fatalf("config-json <pre> block not found: %s", body)
	}
	start += len(open)
	end := strings.Index(body[start:], "</pre>")
	if end < 0 {
		t.Fatalf("config-json <pre> block not closed: %s", body)
	}
	return html.UnescapeString(body[start : start+end])
}

// assertExactKeys fails the test unless m's key set is exactly want — a
// canary so that adding a field to config.Config (or one of its nested
// structs) without also updating the /config allowlist DTO fails a test
// instead of silently leaking onto the dashboard.
func assertExactKeys(t *testing.T, label string, m map[string]json.RawMessage, want []string) {
	t.Helper()
	wantSet := make(map[string]bool, len(want))
	for _, k := range want {
		wantSet[k] = true
	}
	got := make([]string, 0, len(m))
	for k := range m {
		got = append(got, k)
		if !wantSet[k] {
			t.Fatalf("%s: unexpected key %q; got keys=%v, want=%v", label, k, got, want)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%s: key count = %d, want %d; got keys=%v, want=%v", label, len(got), len(want), got, want)
	}
}

// TestConfigPageOnlyExposesAllowlistedKeys is the canary from the review:
// /config must render an explicit allowlist DTO, not the raw config.Config
// struct, so fields like repo.clone_url (which can embed credentials, e.g.
// https://x-access-token:<secret>@github.com/...) or extra per-agent
// fallback settings never reach the page even though the daemon holds them
// in memory.
func TestConfigPageOnlyExposesAllowlistedKeys(t *testing.T) {
	dep := testDeployment(t)
	dep.Config.Repo.CloneURL = "https://x-access-token:should-not-appear@github.com/acme/webapp.git"
	dep.Config.Repo.Path = "/repo"
	dep.Config.Repo.BaseBranch = "main"
	dep.Config.Runners = map[string]config.RunnerCmd{"opencode": {Command: "opencode"}}
	dep.Config.Defaults = config.Defaults{Runner: "opencode", Model: "provider/cheap", TimeoutMinutes: 20,
		FallbackRunner: "claude", FallbackModel: "provider/fallback"}
	dep.Config.Triage = config.Triage{Runner: "opencode", Model: "provider/strong",
		FallbackRunner: "claude", FallbackModel: "provider/fallback"}
	dep.Config.Agents[0].Runner = "opencode"
	dep.Config.Agents[0].Model = "provider/cheap"
	dep.Config.Agents[0].Profile = "agents/security.md"
	dep.Config.Agents[0].TimeoutMinutes = 15
	dep.Config.Agents[0].FallbackRunner = "claude"
	dep.Config.Agents[0].FallbackModel = "provider/fallback"
	dep.Config.Schedules = map[string]config.Schedule{"regular": {Cron: "0 6 * * *", Scope: "diff"}}
	dep.Config.Scan = config.ScanConfig{MaxParallelAgents: 3, MaxFindingsPerAgentPerRun: 10}
	dep.Config.Skills = config.SkillsConfig{GitCommit: true, MaxBytes: 32768}
	dep.Config.Retention = config.RetentionConfig{FinishedRunDays: 30}

	srv, _ := newTestDashServer(t, dep)
	cookie := loginCookie(t, srv)
	rec := get(srv, cookie, "/config")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "should-not-appear") {
		t.Fatal("config page leaked repo.clone_url credentials")
	}

	raw := extractConfigJSON(t, body)
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		t.Fatalf("config JSON did not parse: %v\n%s", err, raw)
	}
	assertExactKeys(t, "top-level", top,
		[]string{"repo", "github", "runners", "defaults", "triage", "agents", "schedules", "scan", "skills", "dashboard", "retention"})

	var repo map[string]json.RawMessage
	if err := json.Unmarshal(top["repo"], &repo); err != nil {
		t.Fatal(err)
	}
	assertExactKeys(t, "repo", repo, []string{"github", "path", "base_branch", "fetch"})

	var gh map[string]json.RawMessage
	if err := json.Unmarshal(top["github"], &gh); err != nil {
		t.Fatal(err)
	}
	assertExactKeys(t, "github", gh, []string{"token_env", "issue_labels", "sync_interval_minutes"})

	var agents []map[string]json.RawMessage
	if err := json.Unmarshal(top["agents"], &agents); err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("agents length = %d, want 1", len(agents))
	}
	assertExactKeys(t, "agents[0]", agents[0], []string{"name", "profile", "group", "runner", "model"})

	var defaults map[string]json.RawMessage
	if err := json.Unmarshal(top["defaults"], &defaults); err != nil {
		t.Fatal(err)
	}
	assertExactKeys(t, "defaults", defaults, []string{"runner", "model", "timeout_minutes", "fallback_runner", "fallback_model"})

	var triage map[string]json.RawMessage
	if err := json.Unmarshal(top["triage"], &triage); err != nil {
		t.Fatal(err)
	}
	assertExactKeys(t, "triage", triage, []string{"runner", "model", "fallback_runner", "fallback_model"})

	var dashboard map[string]json.RawMessage
	if err := json.Unmarshal(top["dashboard"], &dashboard); err != nil {
		t.Fatal(err)
	}
	assertExactKeys(t, "dashboard", dashboard, []string{"host", "port", "origin", "session_ttl_hours", "cookie_secure"})
}

func TestSecurityHeadersOnEveryResponse(t *testing.T) {
	dep := testDeployment(t)
	srv, _ := newTestDashServer(t, dep)
	cookie := loginCookie(t, srv)

	checkHeaders := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		want := map[string]string{
			"Content-Security-Policy": "default-src 'self'",
			"X-Frame-Options":         "DENY",
			"X-Content-Type-Options":  "nosniff",
			"Referrer-Policy":         "no-referrer",
		}
		for k, v := range want {
			if got := rec.Header().Get(k); got != v {
				t.Fatalf("header %s = %q, want %q", k, got, v)
			}
		}
	}

	checkHeaders(t, get(srv, nil, "/login"))
	checkHeaders(t, get(srv, nil, "/"))
	checkHeaders(t, get(srv, cookie, "/"))
	checkHeaders(t, get(srv, cookie, "/audit"))
}
