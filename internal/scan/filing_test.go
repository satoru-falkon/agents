package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

// filingFake is a minimal httptest server modeled on internal/github's fake
// (labels GET/POST, issues POST returning incrementing numbers from 101,
// issues PATCH), with knobs to force failure on specific endpoints so filing
// error-handling paths can be exercised.
type filingFake struct {
	labels  []string
	Created []map[string]any

	failIssuePosts int  // number of subsequent issue-creation POSTs to fail with 500
	failPatch      bool // when true, PATCH issues/N (Reopen) returns 500
}

func newFilingFake(t *testing.T) (*github.Client, *filingFake) {
	t.Helper()
	f := &filingFake{}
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
		f.Created = append(f.Created, b)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": 100 + len(f.Created)})
	})
	mux.HandleFunc("PATCH /repos/acme/webapp/issues/", func(w http.ResponseWriter, r *http.Request) {
		if f.failPatch {
			w.WriteHeader(500)
			return
		}
		var n int
		fmt.Sscanf(r.URL.Path, "/repos/acme/webapp/issues/%d", &n)
		json.NewEncoder(w).Encode(map[string]any{"number": n})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL)), f
}

func TestFileDecisionsFilesAndRecords(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("SQL concat", "export builds sql")
	f.Files = append(f.Files, FileRef{Path: "b.go", Line: 42})
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	gh, fake := newFilingFake(t)

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "provider/m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "file"}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got == nil || got.Status != "filed" || got.IssueNumber == 0 {
		t.Fatalf("finding after filing: %+v", got)
	}
	body := fake.Created[0]["body"].(string)
	for _, want := range []string{
		"agents-fingerprint: " + fp, "Evidence", "opencode", "provider/m",
		"### Files", "`b.go` (line 42)", "not to report this again",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q", want)
		}
	}
	labels := fake.Created[0]["labels"].([]any)
	if len(labels) != 3 { // agent-scan, agent:security, severity:high
		t.Fatalf("labels = %v", labels)
	}
}

func TestFileDecisionsRegressionReopens(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "h")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(fp, 15)
	s.SetFindingStatus(fp, "fixed", "github")
	gh, _ := newFilingFake(t)

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "regression", IssueNumber: 15}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got.Status != "filed" {
		t.Fatalf("regression status = %s", got.Status)
	}
}

func TestFileDecisionsIssueCreateFailureLeavesPendingFile(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "h")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	gh, fake := newFilingFake(t)
	fake.failIssuePosts = 1

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "file"}})
	if err == nil {
		t.Fatal("expected error when CreateIssue fails")
	}
	got, _ := s.GetFinding(fp)
	if got == nil || got.Status != "pending_file" || got.IssueNumber != 0 {
		t.Fatalf("finding after failed filing: %+v", got)
	}
}

func TestFileDecisionsRetriesPendingFile(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("pending title", "pending hint")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: mustJSON(f.Files),
		Evidence: "e", Recommendation: "r"}, run) // leaves status = pending_file, issue_number = 0

	// A second agent's pending_file finding, left by an earlier failed
	// filing attempt, must also be retried in the same call.
	f2 := mkFinding("other pending title", "other pending hint")
	fp2 := fingerprint.Compute("reliability", f2.Category, f2.Files[0].Path, f2.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp2, Agent: "reliability", Category: f2.Category,
		Title: f2.Title, Severity: f2.Severity, FilesJSON: mustJSON(f2.Files),
		Evidence: "e", Recommendation: "r"}, run)

	gh, fake := newFilingFake(t)

	err := RetryPendingFilings(context.Background(), gh, s, []string{"agent-scan"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got == nil || got.Status != "filed" || got.IssueNumber == 0 {
		t.Fatalf("pending finding not retried: %+v", got)
	}
	got2, _ := s.GetFinding(fp2)
	if got2 == nil || got2.Status != "filed" || got2.IssueNumber == 0 {
		t.Fatalf("other agent's pending finding not retried: %+v", got2)
	}
	if len(fake.Created) != 2 {
		t.Fatalf("created issues = %d, want 2", len(fake.Created))
	}
	body := fake.Created[0]["body"].(string)
	if !strings.Contains(body, "agents-fingerprint: "+fp) || !strings.Contains(body, "### Files") {
		t.Errorf("retry body missing sections: %s", body)
	}
	if !strings.Contains(body, "in a retry pass") {
		t.Errorf("retry body missing retry-pass attribution: %s", body)
	}
}

func TestIssueBodyRetryPassAttribution(t *testing.T) {
	f := mkFinding("t", "h")
	body := IssueBody(f, "fp1", "security", "retry", "previous", 0)
	if !strings.Contains(body, "Reported by agent `security` (retry, model `previous`) in a retry pass.") {
		t.Fatalf("retry-pass attribution missing: %s", body)
	}
	body2 := IssueBody(f, "fp1", "security", "opencode", "provider/m", 7)
	if !strings.Contains(body2, "in run #7") {
		t.Fatalf("normal run attribution missing: %s", body2)
	}
}

func TestFileDecisionsRegressionReopenFailureFallsBack(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "h")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(fp, 15)
	s.SetFindingStatus(fp, "fixed", "github")
	gh, fake := newFilingFake(t)
	fake.failPatch = true

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "regression", IssueNumber: 15}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got.Status != "filed" || got.IssueNumber == 0 {
		t.Fatalf("regression fallback status = %+v", got)
	}
	if len(fake.Created) != 1 || !strings.HasPrefix(fake.Created[0]["title"].(string), "Regression of #15: ") {
		t.Fatalf("fallback create issue = %+v", fake.Created)
	}
}
