package scan

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

// syncFake is a minimal httptest server that serves GET /repos/acme/webapp/issues
// with a settable issues list, matching the GitHub API wire format.
type syncFake struct {
	issues []map[string]any
}

func newSyncFake(t *testing.T) (*github.Client, *syncFake) {
	t.Helper()
	f := &syncFake{}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(f.issues)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return github.New("acme/webapp", "tok", github.WithBaseURL(srv.URL)), f
}

// issueJSON builds a GitHub issues API wire shape with the given parameters.
// Defaults: state_reason empty, extraLabel added if non-empty, body defaults to empty or custom.
func issueJSON(n int, state, reason, extraLabel, updated string, body ...string) map[string]any {
	labels := []map[string]string{
		{"name": "agent-scan"},
	}
	if extraLabel != "" {
		labels = append(labels, map[string]string{"name": extraLabel})
	}

	bodyStr := ""
	if len(body) > 0 {
		bodyStr = body[0]
	}

	updatedTime, _ := time.Parse(time.RFC3339, updated)

	return map[string]any{
		"number":       n,
		"state":        state,
		"state_reason": reason,
		"body":         bodyStr,
		"labels": func() []any {
			result := make([]any, len(labels))
			for i, l := range labels {
				result[i] = l
			}
			return result
		}(),
		"updated_at": updatedTime,
	}
}

// assertStatus fetches a finding by fingerprint and asserts its status matches want.
func assertStatus(t *testing.T, s *store.Store, fp, want string) {
	t.Helper()
	got, err := s.GetFinding(fp)
	if err != nil {
		t.Fatalf("GetFinding(%q) error: %v", fp, err)
	}
	if got == nil {
		t.Fatalf("GetFinding(%q) = nil", fp)
	}
	if got.Status != want {
		t.Fatalf("GetFinding(%q).Status = %q, want %q", fp, got.Status, want)
	}
}

func TestSyncVerdicts(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	for i, fp := range []string{"fpA", "fpB", "fpC"} {
		s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: "c",
			Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
		s.SetFindingIssue(fp, 10+i)
	}
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{
		issueJSON(10, "closed", "not_planned", "", "2026-08-15T09:00:00Z"),
		issueJSON(11, "closed", "completed", "", "2026-08-15T10:00:00Z"),
		issueJSON(12, "open", "", "false-positive", "2026-08-15T11:00:00Z"), // label verdict
	}
	if err := SyncVerdicts(context.Background(), gh, s, "agent-scan"); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, s, "fpA", "false_positive")
	assertStatus(t, s, "fpB", "fixed")
	assertStatus(t, s, "fpC", "false_positive")
	wm, _ := s.KVGet("github_sync_watermark")
	if wm != "2026-08-15T11:00:00Z" {
		t.Fatalf("watermark = %q", wm)
	}
}

func TestSyncReopenedRestoresFiled(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	s.InsertFinding(&store.Finding{Fingerprint: "fp1", Agent: "a", Category: "c",
		Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue("fp1", 20)
	s.SetFindingStatus("fp1", "fixed", "github")
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{issueJSON(20, "open", "", "", "2026-08-15T12:00:00Z")}
	SyncVerdicts(context.Background(), gh, s, "agent-scan")
	assertStatus(t, s, "fp1", "filed")
}

func TestSyncResolvesByFingerprintComment(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	s.InsertFinding(&store.Finding{Fingerprint: "fpX", Agent: "a", Category: "c",
		Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	// issue number unknown to the store (e.g. manually re-filed); body carries the fingerprint
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{issueJSON(99, "closed", "not_planned",
		"", "2026-08-15T12:00:00Z", "text <!-- agents-fingerprint: fpX --> more")}
	SyncVerdicts(context.Background(), gh, s, "agent-scan")
	assertStatus(t, s, "fpX", "false_positive")
}
