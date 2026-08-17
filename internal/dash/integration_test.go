package dash

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/scan"
	"github.com/satoru-falkon/agents/internal/sched"
	"github.com/satoru-falkon/agents/internal/store"
)

// bodyString reads and closes resp.Body, failing the test on a read error.
func bodyString(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestServeSmoke drives the full daemon + dashboard loop over real HTTP — an
// httptest.NewServer wrapping Server.Handler(), exercised through a
// cookie-jar http.Client so it sees exactly what a browser would (Set-Cookie
// handling, 303-redirect following) rather than the direct-ServeHTTP
// shortcut the rest of the package's tests use. It reuses the e2e fixture
// helpers from actions_test.go (actionsE2EOrigin, actionsE2EGH,
// writeActionsE2EDeployment): internal/scan's own e2e helpers live in its
// _test package and aren't importable here without an import cycle, per
// this task's brief.
func TestServeSmoke(t *testing.T) {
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
	st, err := store.Open(filepath.Join(t.TempDir(), "smoke.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	gh := actionsE2EGH(t)

	finding := scan.Finding{
		Title: "hardcoded credential in config loader", Severity: "high", Category: "hardcoded-secret",
		Files:           []scan.FileRef{{Path: "main.go", Line: 1}},
		Evidence:        "main.go embeds a literal API key",
		Recommendation:  "load the credential from the environment instead",
		FingerprintHint: "hardcoded-secret-main",
	}
	report, _ := json.Marshal(scan.AgentReport{Findings: []scan.Finding{finding}, Notes: ""})
	scanReport := "BEGIN_AGENTS_JSON\n" + string(report) + "\nEND_AGENTS_JSON"
	// The queue holds only the scan report. This is a fresh store's first
	// run: Dedup's triage call is skipped because there are no existing
	// "filed" findings to compare a new candidate against (its
	// len(open)==0 early return in internal/scan/dedup.go), and
	// Retrospective no-ops (no retro-pending findings, empty notes) — so
	// neither makes a second call against the fake runner.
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

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	// --- cookie-jar login; the 303 to "/" is followed automatically, so
	// this response IS the runs page, cookie and all. ---
	loginResp, err := client.PostForm(ts.URL+"/login", url.Values{"username": {"alice"}, "password": {testPassword}})
	if err != nil {
		t.Fatal(err)
	}
	runsPage := bodyString(t, loginResp)
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("post-login page status = %d, want 200 (redirect followed); body=%s", loginResp.StatusCode, runsPage)
	}
	m := csrfInputRe.FindStringSubmatch(runsPage)
	if m == nil {
		t.Fatalf("could not find csrf token on runs page: %s", runsPage)
	}
	csrf := m[1]

	// --- POST /actions/scan with CSRF ---
	triggerResp, err := client.PostForm(ts.URL+"/actions/scan", url.Values{"group": {"regular"}, "csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	triggerBody := bodyString(t, triggerResp)
	if triggerResp.StatusCode != http.StatusOK {
		t.Fatalf("post-trigger page status = %d, want 200 (redirect followed); body=%s", triggerResp.StatusCode, triggerBody)
	}

	// --- poll / until the run row shows done, hard-capped at 10s ---
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := client.Get(ts.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		runsPage = bodyString(t, resp)
		if strings.Contains(runsPage, "chip-done") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not reach done within 10s; last runs page:\n%s", runsPage)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// --- GET /runs/1: agent name, fallback-free model, filed finding ---
	runResp, err := client.Get(ts.URL + "/runs/1")
	if err != nil {
		t.Fatal(err)
	}
	runPage := bodyString(t, runResp)
	if runResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /runs/1 status = %d, want 200; body=%s", runResp.StatusCode, runPage)
	}
	if !strings.Contains(runPage, "security") {
		t.Fatalf("run detail missing agent name %q: %s", "security", runPage)
	}
	if !strings.Contains(runPage, "fake-model") {
		t.Fatalf("run detail missing model %q: %s", "fake-model", runPage)
	}
	if !strings.Contains(runPage, finding.Title) {
		t.Fatalf("run detail missing filed finding title %q: %s", finding.Title, runPage)
	}

	// --- GET /findings shows it filed ---
	findingsResp, err := client.Get(ts.URL + "/findings")
	if err != nil {
		t.Fatal(err)
	}
	findingsPage := bodyString(t, findingsResp)
	if !strings.Contains(findingsPage, finding.Title) {
		t.Fatalf("findings page missing the filed finding title: %s", findingsPage)
	}
	if !strings.Contains(findingsPage, "chip-filed") {
		t.Fatalf("findings page finding is not shown as filed: %s", findingsPage)
	}

	fp := fingerprint.Compute("security", finding.Category, finding.Files[0].Path, finding.FingerprintHint)

	// --- POST the finding to false_positive ---
	statusResp, err := client.PostForm(ts.URL+"/findings/"+fp+"/status",
		url.Values{"status": {"false_positive"}, "csrf": {csrf}})
	if err != nil {
		t.Fatal(err)
	}
	statusBody := bodyString(t, statusResp)
	if statusResp.StatusCode != http.StatusOK {
		t.Fatalf("post-status-change page status = %d, want 200 (redirect followed); body=%s", statusResp.StatusCode, statusBody)
	}

	got, err := st.GetFinding(fp)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Status != "false_positive" {
		t.Fatalf("finding after status change = %+v, want status=false_positive", got)
	}

	// --- GET /audit contains scan_trigger and the finding's status change ---
	auditResp, err := client.Get(ts.URL + "/audit")
	if err != nil {
		t.Fatal(err)
	}
	auditPage := bodyString(t, auditResp)
	if !strings.Contains(auditPage, "scan_trigger") {
		t.Fatalf("audit page missing scan_trigger: %s", auditPage)
	}
	if !strings.Contains(auditPage, "finding_status") {
		t.Fatalf("audit page missing finding_status: %s", auditPage)
	}
	if !strings.Contains(auditPage, "false_positive") {
		t.Fatalf("audit page missing the false_positive status-change detail: %s", auditPage)
	}
}
