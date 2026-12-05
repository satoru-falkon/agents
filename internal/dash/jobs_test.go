package dash

import (
	"net/http"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/store"
)

func workDeployment(t *testing.T) *config.Deployment {
	t.Helper()
	dep := testDeployment(t)
	dep.Config.Modes.Work = &config.WorkConfig{Enabled: true}
	return dep
}

func seedJob(t *testing.T, st *store.Store, issue int, state, checkpoint string) {
	t.Helper()
	job, err := st.CreateJob(issue, "Fix the thing", state)
	if err != nil {
		t.Fatal(err)
	}
	job.Branch = "agent/issue-42"
	job.PRURL = "https://example.test/pr/42"
	job.Checkpoint = checkpoint
	if err := st.UpdateJob(job); err != nil {
		t.Fatal(err)
	}
}

func TestJobsPageShowsActiveJob(t *testing.T) {
	dep := workDeployment(t)
	srv, st := newTestDashServer(t, dep)
	seedJob(t, st, 42, "implementing", `{}`)
	if err := st.AddJobEvent(42, "planning", "triage ready"); err != nil {
		t.Fatal(err)
	}
	if err := st.AddJobEvent(42, "implementing", "plan reviewed"); err != nil {
		t.Fatal(err)
	}

	rec := get(srv, loginCookie(t, srv), "/jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"Fix the thing", "Implement", "/jobs/42", "agent/issue-42",
		"https://example.test/pr/42", "Details", "Triage",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("jobs page missing %q: %s", want, body)
		}
	}
}

func TestJobDetailShowsCheckpointAndTimeline(t *testing.T) {
	dep := workDeployment(t)
	srv, st := newTestDashServer(t, dep)
	checkpoint := `{
		"scope": "A narrow scope for the job.",
		"acceptance_criteria": ["first criterion", "second criterion"],
		"plan": "## Plan\n### Task T1: change the thing",
		"commit_sha": "abc123",
		"model_attribution": ["provider/model"],
		"validation": [{"command": "make check", "status": "passed", "evidence": "ok", "duration_ms": 12}],
		"reviews": [{"agent": "qa", "blocking": [{"summary": "blocking thing", "details": "because"}], "important": [], "suggestions": []}]
	}`
	seedJob(t, st, 42, "done", checkpoint)
	for _, event := range []store.JobEvent{
		{State: "planning", Detail: "triage ready", CreatedAt: "2026-12-05T10:00:00Z"},
		{State: "done", Detail: "https://example.test/pr/42", CreatedAt: "2026-12-05T10:05:00Z"},
	} {
		if err := st.AddJobEvent(42, event.State, event.Detail); err != nil {
			t.Fatal(err)
		}
	}

	rec := get(srv, loginCookie(t, srv), "/jobs/42")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"A narrow scope for the job.", "first criterion", "second criterion",
		"make check", "qa", "blocking thing", "triage ready", "abc123",
		"provider/model", "Plan", "Timeline", "Complete",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("job detail missing %q: %s", want, body)
		}
	}
}

func TestJobDetailNotFound(t *testing.T) {
	dep := workDeployment(t)
	srv, _ := newTestDashServer(t, dep)
	rec := get(srv, loginCookie(t, srv), "/jobs/999")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
}

func TestWorkOnlyRootRedirectsToJobs(t *testing.T) {
	dep := workDeployment(t)
	dep.Config.Agents = nil
	srv, _ := newTestDashServer(t, dep)
	rec := get(srv, loginCookie(t, srv), "/")
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusFound)
	}
	if loc := rec.Header().Get("Location"); loc != "/jobs" {
		t.Fatalf("Location = %q, want /jobs", loc)
	}
}

func TestWorkOnlyNavHidesRuns(t *testing.T) {
	dep := workDeployment(t)
	dep.Config.Agents = nil
	srv, _ := newTestDashServer(t, dep)
	rec := get(srv, loginCookie(t, srv), "/jobs")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, ">Runs</a>") {
		t.Fatal("Runs nav link shown in a work-only deployment")
	}
	if !strings.Contains(body, ">Jobs</a>") {
		t.Fatal("Jobs nav link missing in a work-only deployment")
	}
}

func TestJobsNavHiddenWithoutWorkMode(t *testing.T) {
	dep := testDeployment(t)
	srv, _ := newTestDashServer(t, dep)
	rec := get(srv, loginCookie(t, srv), "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), `href="/jobs"`) {
		t.Fatal("Jobs nav link shown without work mode")
	}
}
