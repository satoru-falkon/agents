package scan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

// e2eOrigin creates a minimal git origin (Task 6's makeOrigin pattern) with
// one Go file carrying a deliberate flaw, on branch main.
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
// and issue listing (for SyncVerdicts), modeled on the package's other fakes
// (filingFake, syncFake).
type e2eGH struct {
	labels  []string
	created []map[string]any
	issues  []map[string]any // wire-shape entries served by GET /issues

	failIssuePosts int // number of subsequent issue-creation POSTs to fail with 500
}

func newE2EGH(t *testing.T) (*github.Client, *e2eGH) {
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
		if f.failIssuePosts > 0 {
			f.failIssuePosts--
			w.WriteHeader(500)
			return
		}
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
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL)), f
}

// writeE2EDeployment writes a minimal deployment dir: config.json (one agent
// "security" on runner "fake", schedule "regular" scope "full"), its profile,
// and an empty skills/ dir.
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

// TestEndToEnd drives the full loop with a fake runner and a fake GitHub:
// scan finds an issue → verdict arrives → retro learns → second scan stays quiet.
//
// Note on queue shape: Dedup short-circuits before ever calling the triage
// runner when there are no existing "filed" findings yet to compare against
// (internal/scan/dedup.go's `len(open) == 0` early return) — so on this
// deployment's very first run there is no pre-existing filed issue for a new
// finding to be triaged against, and no triage call happens. That differs
// from the original task brief's queue sketch (written before that
// optimization landed in Task 10's review fixes); the current source is
// authoritative, so run 1's queue here has no triage entry.
func TestEndToEnd(t *testing.T) {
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
	st := testStore(t)
	gh, fake := newE2EGH(t)

	finding := Finding{
		Title: "shell injection via os/exec", Severity: "high", Category: "command-injection",
		Files:           []FileRef{{Path: "main.go", Line: 6}},
		Evidence:        "run() passes an untrusted string straight into `sh -c`",
		Recommendation:  "avoid shell interpolation; build argv directly instead of a shell string",
		FingerprintHint: "shell-injection-run",
	}
	report1, _ := json.Marshal(AgentReport{Findings: []Finding{finding},
		Notes: "searched for other exec.Command call sites; found none"})
	scanReport1 := "BEGIN_AGENTS_JSON\n" + string(report1) + "\nEND_AGENTS_JSON"
	retroSkillV1 := "BEGIN_AGENTS_SKILL\n# Security skill\n- watch for shell command construction via sh -c\nEND_AGENTS_SKILL"

	fakeRunner := &runner.Fake{Queue: []string{scanReport1, retroSkillV1}}
	env := &Env{Dep: dep, Store: st, Repo: repo, GH: gh, Runners: map[string]runner.Runner{"fake": fakeRunner}}

	runID, err := Run(ctx, env, "regular", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var state string
	if err := st.DB.QueryRow(`SELECT state FROM runs WHERE id = ?`, runID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "done" {
		t.Fatalf("run 1 state = %q, want done", state)
	}
	if len(fake.created) != 1 {
		t.Fatalf("created issues after run 1 = %d, want 1", len(fake.created))
	}
	fp := fingerprint.Compute("security", finding.Category, finding.Files[0].Path, finding.FingerprintHint)
	got, err := st.GetFinding(fp)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Status != "filed" {
		t.Fatalf("finding after run 1 = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "skills", "security", "SKILL.md")); err != nil {
		t.Fatalf("skill file missing after run 1: %v", err)
	}

	// A human closes the filed issue as not planned: the finding is a false positive.
	fake.issues[0]["state"] = "closed"
	fake.issues[0]["state_reason"] = "not_planned"
	fake.issues[0]["updated_at"] = "2026-08-15T09:00:00Z"

	report2, _ := json.Marshal(AgentReport{Findings: []Finding{finding}, Notes: ""})
	scanReport2 := "BEGIN_AGENTS_JSON\n" + string(report2) + "\nEND_AGENTS_JSON"
	retroSkillV2 := "BEGIN_AGENTS_SKILL\n# Security skill\n- sh -c wrapping flagged here was a verified false positive\nEND_AGENTS_SKILL"
	fakeRunner.Queue = []string{scanReport2, retroSkillV2} // no triage entry: exact-fingerprint match skips before triage

	runID2, err := Run(ctx, env, "regular", "", "")
	if err != nil {
		t.Fatal(err)
	}
	var state2 string
	if err := st.DB.QueryRow(`SELECT state FROM runs WHERE id = ?`, runID2).Scan(&state2); err != nil {
		t.Fatal(err)
	}
	if state2 != "done" {
		t.Fatalf("run 2 state = %q, want done", state2)
	}
	if len(fake.created) != 1 {
		t.Fatalf("created issues after run 2 = %d, want still 1 (hard block)", len(fake.created))
	}
	got2, err := st.GetFinding(fp)
	if err != nil {
		t.Fatal(err)
	}
	if got2 == nil || got2.Status != "false_positive" {
		t.Fatalf("finding after run 2 = %+v, want false_positive", got2)
	}
	rev, _, err := st.LatestSkillRevision("security")
	if err != nil {
		t.Fatal(err)
	}
	if rev != 2 {
		t.Fatalf("skill revision after run 2 = %d, want 2", rev)
	}
}

// TestQuietRepoMaintenanceRun covers the "quiet repo" path: when a run's
// snapshot SHA matches the last successful commit for the group, Run() skips
// scanning entirely (no agent_runs rows) and instead does maintenance work —
// RetryPendingFilings for any agent's stranded pending_file findings, and
// Retrospective for any agent with retro-pending findings — then finishes
// "done". Run 1 is a real (forced-diff) scan that files a finding; a human
// then closes it as not planned (making it retro-pending), a second
// pending_file finding is seeded directly (simulating an earlier failed
// filing), and run 2 — with no new commit on origin — must land on the
// maintenance path.
func TestQuietRepoMaintenanceRun(t *testing.T) {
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
	st := testStore(t)
	gh, fake := newE2EGH(t)

	finding := Finding{
		Title: "shell injection via os/exec", Severity: "high", Category: "command-injection",
		Files:           []FileRef{{Path: "main.go", Line: 6}},
		Evidence:        "run() passes an untrusted string straight into `sh -c`",
		Recommendation:  "avoid shell interpolation; build argv directly instead of a shell string",
		FingerprintHint: "shell-injection-run",
	}
	report1, _ := json.Marshal(AgentReport{Findings: []Finding{finding},
		Notes: "searched for other exec.Command call sites; found none"})
	scanReport1 := "BEGIN_AGENTS_JSON\n" + string(report1) + "\nEND_AGENTS_JSON"
	retroSkillV1 := "BEGIN_AGENTS_SKILL\n# Security skill\n- watch for shell command construction via sh -c\nEND_AGENTS_SKILL"

	fakeRunner := &runner.Fake{Queue: []string{scanReport1, retroSkillV1}}
	env := &Env{Dep: dep, Store: st, Repo: repo, GH: gh, Runners: map[string]runner.Runner{"fake": fakeRunner}}

	// Run 1: forced to "diff" scope. It's the first run for this store, so it
	// has no baseline and Run() falls back to a full scan.
	runID1, err := Run(ctx, env, "regular", "diff", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 1 {
		t.Fatalf("created issues after run 1 = %d, want 1", len(fake.created))
	}

	// A human closes the filed issue as not planned: the finding becomes a
	// retro-pending false positive.
	fake.issues[0]["state"] = "closed"
	fake.issues[0]["state_reason"] = "not_planned"
	fake.issues[0]["updated_at"] = "2026-08-15T09:00:00Z"

	// Simulate an earlier filing failure: a pending_file finding with no
	// issue number, sitting in the store from before this run.
	pending := mkFinding("pending finding", "quiet-repo-pending-hint")
	pendingFP := fingerprint.Compute("security", pending.Category, pending.Files[0].Path, pending.FingerprintHint)
	if err := st.InsertFinding(&store.Finding{Fingerprint: pendingFP, Agent: "security",
		Category: pending.Category, Title: pending.Title, Severity: pending.Severity,
		FilesJSON: mustJSON(pending.Files), Evidence: pending.Evidence,
		Recommendation: pending.Recommendation}, runID1); err != nil {
		t.Fatal(err)
	}

	// No new commit lands on origin, so run 2's snapshot SHA matches run 1's:
	// the maintenance path runs instead of a scan. Its runner queue holds
	// only the retrospective's answer — no scan, no triage entries expected.
	retroSkillV2 := "BEGIN_AGENTS_SKILL\n# Security skill\n- sh -c wrapping flagged here was a verified false positive\nEND_AGENTS_SKILL"
	fakeRunner.Queue = []string{retroSkillV2}

	runID2, err := Run(ctx, env, "regular", "diff", "")
	if err != nil {
		t.Fatal(err)
	}
	var state2 string
	if err := st.DB.QueryRow(`SELECT state FROM runs WHERE id = ?`, runID2).Scan(&state2); err != nil {
		t.Fatal(err)
	}
	if state2 != "done" {
		t.Fatalf("run 2 state = %q, want done", state2)
	}

	got, err := st.GetFinding(pendingFP)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Status != "filed" || got.IssueNumber == 0 {
		t.Fatalf("pending finding after maintenance run = %+v, want filed with an issue number", got)
	}

	rev, _, err := st.LatestSkillRevision("security")
	if err != nil {
		t.Fatal(err)
	}
	if rev != 2 {
		t.Fatalf("skill revision after maintenance run = %d, want 2 (retro-pending FP consumed)", rev)
	}

	var agentRunCount int
	if err := st.DB.QueryRow(`SELECT COUNT(*) FROM agent_runs WHERE run_id = ?`, runID2).Scan(&agentRunCount); err != nil {
		t.Fatal(err)
	}
	if agentRunCount != 0 {
		t.Fatalf("agent_runs for maintenance run = %d, want 0", agentRunCount)
	}
}

// TestQuietRepoMaintenanceRunPartialOnFilingError covers maintenanceRun's
// error handling: a RetryPendingFilings failure must degrade the run to
// "partial", matching Run()'s own anyFailed semantics for filing and
// retrospective errors in the normal scan path — not silently report "done".
func TestQuietRepoMaintenanceRunPartialOnFilingError(t *testing.T) {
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
	st := testStore(t)
	gh, fake := newE2EGH(t)

	finding := Finding{
		Title: "shell injection via os/exec", Severity: "high", Category: "command-injection",
		Files:           []FileRef{{Path: "main.go", Line: 6}},
		Evidence:        "run() passes an untrusted string straight into `sh -c`",
		Recommendation:  "avoid shell interpolation; build argv directly instead of a shell string",
		FingerprintHint: "shell-injection-run",
	}
	report1, _ := json.Marshal(AgentReport{Findings: []Finding{finding},
		Notes: "searched for other exec.Command call sites; found none"})
	scanReport1 := "BEGIN_AGENTS_JSON\n" + string(report1) + "\nEND_AGENTS_JSON"
	retroSkillV1 := "BEGIN_AGENTS_SKILL\n# Security skill\n- watch for shell command construction via sh -c\nEND_AGENTS_SKILL"

	fakeRunner := &runner.Fake{Queue: []string{scanReport1, retroSkillV1}}
	env := &Env{Dep: dep, Store: st, Repo: repo, GH: gh, Runners: map[string]runner.Runner{"fake": fakeRunner}}

	// Run 1: forced to "diff" scope; first run for this store, no baseline,
	// falls back to a full scan and files the finding normally.
	runID1, err := Run(ctx, env, "regular", "diff", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.created) != 1 {
		t.Fatalf("created issues after run 1 = %d, want 1", len(fake.created))
	}

	// A stranded pending_file finding, as if an earlier filing attempt failed
	// (no issue number yet).
	pending := mkFinding("pending finding", "quiet-repo-partial-hint")
	pendingFP := fingerprint.Compute("security", pending.Category, pending.Files[0].Path, pending.FingerprintHint)
	if err := st.InsertFinding(&store.Finding{Fingerprint: pendingFP, Agent: "security",
		Category: pending.Category, Title: pending.Title, Severity: pending.Severity,
		FilesJSON: mustJSON(pending.Files), Evidence: pending.Evidence,
		Recommendation: pending.Recommendation}, runID1); err != nil {
		t.Fatal(err)
	}

	// No new commit lands on origin, so run 2 takes the maintenance path.
	// Force its RetryPendingFilings call to fail: no retro-pending findings
	// exist, so the runner queue stays empty (no scan, no retrospective).
	fake.failIssuePosts = 1
	fakeRunner.Queue = nil

	runID2, err := Run(ctx, env, "regular", "diff", "")
	if err != nil {
		t.Fatal(err)
	}
	var state2 string
	if err := st.DB.QueryRow(`SELECT state FROM runs WHERE id = ?`, runID2).Scan(&state2); err != nil {
		t.Fatal(err)
	}
	if state2 != "partial" {
		t.Fatalf("run 2 state = %q, want partial", state2)
	}

	got, err := st.GetFinding(pendingFP)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Status != "pending_file" || got.IssueNumber != 0 {
		t.Fatalf("pending finding after failed retry = %+v, want still pending_file", got)
	}
}

// TestRunFallbackAttribution covers the runner-fallback path: the primary
// runner errors, the fallback answers, and the agent_run row records the
// fallback's model as the one that actually produced the result.
func TestRunFallbackAttribution(t *testing.T) {
	origin := e2eOrigin(t)
	dir := writeE2EDeployment(t, origin)
	// Rewrite runners/defaults/triage to a broken primary + working fallback.
	cfgPath := filepath.Join(dir, "config.json")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	s = replaceOnce(t, s, `"runners": { "fake": { "command": "true" } }`,
		`"runners": { "primary": { "command": "true" }, "fallback": { "command": "true" } }`)
	s = replaceOnce(t, s, `"defaults": { "runner": "fake", "model": "fake-model", "timeout_minutes": 5 }`,
		`"defaults": { "runner": "primary", "model": "primary-model", "fallback_runner": "fallback", "fallback_model": "fallback-model", "timeout_minutes": 5 }`)
	s = replaceOnce(t, s, `"triage": { "runner": "fake", "model": "fake-model" }`,
		`"triage": { "runner": "primary", "model": "triage-model" }`)
	if err := os.WriteFile(cfgPath, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	dep, err := config.Load(dir)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	repo, err := gitrepo.Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	if err != nil {
		t.Fatal(err)
	}
	st := testStore(t)

	// GitHub fake always fails fast: filing isn't what this test checks, and a
	// fresh store means Dedup never calls the triage runner either (no
	// existing "filed" findings to compare a new one against).
	badGH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }))
	t.Cleanup(badGH.Close)
	gh := github.New("acme/webapp", "tok", github.WithBaseURL(badGH.URL))

	finding := mkFinding("something to report", "fallback-attrib-hint")
	report, _ := json.Marshal(AgentReport{Findings: []Finding{finding}, Notes: ""})
	scanReport := "BEGIN_AGENTS_JSON\n" + string(report) + "\nEND_AGENTS_JSON"

	primary := &runner.Fake{Err: errors.New("primary runner boom")}
	fallback := &runner.Fake{Queue: []string{scanReport}}
	env := &Env{Dep: dep, Store: st, Repo: repo, GH: gh,
		Runners: map[string]runner.Runner{"primary": primary, "fallback": fallback}}

	runID, err := Run(ctx, env, "regular", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(primary.Calls) != 1 {
		t.Fatalf("primary calls = %d, want 1", len(primary.Calls))
	}
	if len(fallback.Calls) != 1 {
		t.Fatalf("fallback calls = %d, want 1", len(fallback.Calls))
	}
	var model string
	if err := st.DB.QueryRow(`SELECT model FROM agent_runs WHERE run_id = ? AND agent = ?`,
		runID, "security").Scan(&model); err != nil {
		t.Fatal(err)
	}
	if model != "fallback-model" {
		t.Fatalf("agent_run model = %q, want fallback-model", model)
	}
}

func replaceOnce(t *testing.T, s, old, new string) string {
	t.Helper()
	if !strings.Contains(s, old) {
		t.Fatalf("fixture missing %q to replace", old)
	}
	return strings.Replace(s, old, new, 1)
}
