package sched

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/store"
)

// e2eOrigin creates a minimal git origin with one Go file, on branch main.
// Adapted from internal/scan/workflow_test.go's e2eOrigin helper.
func e2eOrigin(t *testing.T) string {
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
	src := "package main\n\nimport \"os/exec\"\n\n" +
		"func run(cmd string) { exec.Command(\"sh\", \"-c\", cmd).Run() } // flaw: unsanitized shell input\n"
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "c1")
	return dir
}

// e2eGH is a minimal httptest GitHub fake covering labels, issue creation,
// and issue listing. Adapted from internal/scan/workflow_test.go's e2eGH.
type e2eGH struct {
	labels  []string
	created []map[string]any
	issues  []map[string]any
}

func newE2EGH(t *testing.T) *github.Client {
	t.Helper()
	f := &e2eGH{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, l := range f.labels {
			out = append(out, map[string]string{"name": l})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		f.labels = append(f.labels, b["name"])
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(b)
	})
	mux.HandleFunc("POST /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		n := 901 + len(f.created)
		f.created = append(f.created, b)
		var labelObjs []map[string]string
		if raw, ok := b["labels"].([]any); ok {
			for _, l := range raw {
				if s, ok := l.(string); ok {
					labelObjs = append(labelObjs, map[string]string{"name": s})
				}
			}
		}
		f.issues = append(f.issues, map[string]any{
			"number": n, "state": "open", "state_reason": "",
			"body": b["body"], "labels": labelObjs, "updated_at": "2026-08-15T08:00:00Z",
		})
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": n})
	})
	mux.HandleFunc("GET /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(f.issues)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL))
}

// writeE2EDeployment writes a minimal deployment dir: config.json (one agent
// "security" on runner "fake", schedule "regular" cron "0 6 * * *" scope
// "full"), its profile, and an empty skills/ dir. Adapted from
// internal/scan/workflow_test.go's writeE2EDeployment.
func writeE2EDeployment(t *testing.T, cloneURL string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	profile := "You are a security reviewer. Report only concrete, evidenced vulnerabilities.\n"
	if err := os.WriteFile(filepath.Join(dir, "agents", "security.md"), []byte(profile), 0o644); err != nil {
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
  "retention": { "finished_run_days": 60 }
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// newTestSched builds a real Env exactly the way workflow_test.go's e2e
// helper does (fixture origin repo, fake GitHub server, fake runner with a
// queue for one full scan: a scan report followed by a retrospective skill),
// wired to the "regular" schedule group (cron "0 6 * * *", scope "full").
func newTestSched(t *testing.T) (*Sched, *scan.Env) {
	t.Helper()
	origin := e2eOrigin(t)
	dir := writeE2EDeployment(t, origin)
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
	gh := newE2EGH(t)

	finding := scan.Finding{
		Title: "shell injection via os/exec", Severity: "high", Category: "command-injection",
		Files:           []scan.FileRef{{Path: "main.go", Line: 6}},
		Evidence:        "run() passes an untrusted string straight into `sh -c`",
		Recommendation:  "avoid shell interpolation; build argv directly instead of a shell string",
		FingerprintHint: "shell-injection-run",
	}
	report, _ := json.Marshal(scan.AgentReport{Findings: []scan.Finding{finding},
		Notes: "searched for other exec.Command call sites; found none"})
	scanReport := "BEGIN_AGENTS_JSON\n" + string(report) + "\nEND_AGENTS_JSON"
	retroSkill := "BEGIN_AGENTS_SKILL\n# Security skill\n- watch for shell command construction via sh -c\nEND_AGENTS_SKILL"

	fakeRunner := &runner.Fake{Queue: []string{scanReport, retroSkill}}
	env := &scan.Env{Dep: dep, Store: st, Repo: repo, GH: gh, Runners: map[string]runner.Runner{"fake": fakeRunner}}
	return New(env), env
}

type runRow struct {
	ID    int64
	State string
}

func listRuns(t *testing.T, env *scan.Env) []runRow {
	t.Helper()
	rows, err := env.Store.DB.Query(`SELECT id, state FROM runs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []runRow
	for rows.Next() {
		var r runRow
		if err := rows.Scan(&r.ID, &r.State); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func countRunsByState(t *testing.T, env *scan.Env, state string) int {
	t.Helper()
	var n int
	if err := env.Store.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE state = ?`, state).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// activeState reports whether a run row exists that hasn't finished yet.
func activeState(t *testing.T, env *scan.Env) bool {
	t.Helper()
	var n int
	if err := env.Store.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE finished_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("condition not met within timeout")
	}
}

// blockingRunner wraps a runner.Runner and blocks its first (and any
// subsequent, since the release channel stays closed) Run call until release
// is closed.
type blockingRunner struct {
	inner   runner.Runner
	release chan struct{}
}

func (b *blockingRunner) Run(ctx context.Context, req runner.RunRequest) (runner.RunResult, error) {
	select {
	case <-b.release:
	case <-ctx.Done():
		return runner.RunResult{}, ctx.Err()
	}
	return b.inner.Run(ctx, req)
}

// makeBlockingRunner swaps env.Runners["fake"] for a blockingRunner wrapping
// the original, and returns a func that releases it.
func makeBlockingRunner(env *scan.Env) func() {
	release := make(chan struct{})
	orig := env.Runners["fake"]
	env.Runners["fake"] = &blockingRunner{inner: orig, release: release}
	var once sync.Once
	return func() {
		once.Do(func() { close(release) })
	}
}

func TestTriggerRunsAndSingleFlights(t *testing.T) {
	s, env := newTestSched(t) // fake runner queue: scan report + retro skill
	if err := s.Trigger("regular", ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		runs := listRuns(t, env)
		return len(runs) >= 1 && (runs[0].State == "done" || runs[0].State == "partial")
	})
}

func TestTriggerWhileActiveRecordsSkipped(t *testing.T) {
	s, env := newTestSched(t)
	release := makeBlockingRunner(env)
	s.Trigger("regular", "")
	waitFor(t, 2*time.Second, func() bool { return activeState(t, env) })
	if err := s.Trigger("regular", ""); err != ErrBusy {
		t.Fatalf("want ErrBusy, got %v", err)
	}
	release()
	waitFor(t, 5*time.Second, func() bool {
		return countRunsByState(t, env, "skipped") == 1
	})
}

func TestPausedTickRecordsSkipped(t *testing.T) {
	s, env := newTestSched(t)
	s.SetPaused(true)
	s.tick("regular")
	if n := countRunsByState(t, env, "skipped"); n != 1 {
		t.Fatalf("skipped = %d", n)
	}
	if !s.Paused() {
		t.Fatal("paused flag lost")
	}
}
