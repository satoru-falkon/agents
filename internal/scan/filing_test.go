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

// newFilingFake spins up a minimal httptest server modeled on internal/github's
// fake (labels GET/POST, issues POST returning incrementing numbers from 101,
// issues PATCH) and returns a wired *github.Client plus the created-issue payloads.
func newFilingFake(t *testing.T) (*github.Client, *[]map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	var labels []string
	var created []map[string]any

	mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, l := range labels {
			out = append(out, map[string]string{"name": l})
		}
		json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		labels = append(labels, b["name"])
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(b)
	})
	mux.HandleFunc("POST /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		created = append(created, b)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": 100 + len(created)})
	})
	mux.HandleFunc("PATCH /repos/acme/webapp/issues/", func(w http.ResponseWriter, r *http.Request) {
		var n int
		fmt.Sscanf(r.URL.Path, "/repos/acme/webapp/issues/%d", &n)
		json.NewEncoder(w).Encode(map[string]any{"number": n})
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL)), &created
}

func TestFileDecisionsFilesAndRecords(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("SQL concat", "export builds sql")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	gh, created := newFilingFake(t) // returns *github.Client and *[]map[string]any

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
	body := (*created)[0]["body"].(string)
	for _, want := range []string{"agents-fingerprint: " + fp, "Evidence", "opencode", "provider/m"} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q", want)
		}
	}
	labels := (*created)[0]["labels"].([]any)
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
