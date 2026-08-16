package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fmtSscanfPath parses the issue number from a path like /repos/acme/webapp/issues/7
func fmtSscanfPath(path string, n *int) (int, error) {
	return fmt.Sscanf(path, "/repos/acme/webapp/issues/%d", n)
}

// fakeGitHub records requests and serves canned responses.
type fakeGitHub struct {
	mux     *http.ServeMux
	created []map[string]any
	patched map[int]map[string]any
	labels  []string
	issues  []map[string]any // served by list endpoint
}

func newFake(t *testing.T) (*fakeGitHub, *Client) {
	t.Helper()
	f := &fakeGitHub{mux: http.NewServeMux(), patched: map[int]map[string]any{}, labels: []string{"agent-scan"}}
	f.mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, l := range f.labels {
			out = append(out, map[string]string{"name": l})
		}
		json.NewEncoder(w).Encode(out)
	})
	f.mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		f.labels = append(f.labels, b["name"])
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(b)
	})
	f.mux.HandleFunc("POST /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		f.created = append(f.created, b)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": 100 + len(f.created)})
	})
	f.mux.HandleFunc("GET /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(f.issues)
	})
	f.mux.HandleFunc("PATCH /repos/acme/webapp/issues/", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		var n int
		if _, err := fmtSscanfPath(r.URL.Path, &n); err != nil {
			w.WriteHeader(400)
			return
		}
		f.patched[n] = b
		json.NewEncoder(w).Encode(map[string]any{"number": n})
	})
	srv := httptest.NewServer(f.mux)
	t.Cleanup(srv.Close)
	return f, New("acme/webapp", "tok", WithBaseURL(srv.URL))
}

func TestCreateIssueAndEnsureLabels(t *testing.T) {
	f, c := newFake(t)
	if err := c.EnsureLabels(context.Background(), []string{"agent-scan", "agent:security"}); err != nil {
		t.Fatal(err)
	}
	if len(f.labels) != 2 {
		t.Fatalf("labels = %v", f.labels) // only the missing one created
	}
	n, err := c.CreateIssue(context.Background(), "Title", "Body", []string{"agent-scan"})
	if err != nil || n != 101 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if f.created[0]["title"] != "Title" {
		t.Fatalf("payload = %v", f.created[0])
	}
}

func TestListUpdatedIssues(t *testing.T) {
	f, c := newFake(t)
	f.issues = []map[string]any{{
		"number": 7, "state": "closed", "state_reason": "not_planned",
		"body":       "x <!-- agents-fingerprint: abc -->",
		"labels":     []map[string]string{{"name": "agent-scan"}},
		"updated_at": "2026-08-15T10:00:00Z",
	}}
	got, err := c.ListUpdatedIssues(context.Background(), "agent-scan", time.Time{})
	if err != nil || len(got) != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	i := got[0]
	if i.Number != 7 || i.StateReason != "not_planned" || i.Labels[0] != "agent-scan" {
		t.Fatalf("issue = %+v", i)
	}
}

func TestEnsureLabelsTreatsAlreadyExistsAsSuccess(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode([]map[string]string{}) // repo reports the label missing...
	})
	mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		// ...but a concurrent creator (or a >100-label repo listing gap) means
		// the create 422s as already existing. That must not be a hard failure.
		w.WriteHeader(422)
		json.NewEncoder(w).Encode(map[string]any{
			"errors": []map[string]string{{"code": "already_exists"}},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	c := New("acme/webapp", "tok", WithBaseURL(srv.URL))

	if err := c.EnsureLabels(context.Background(), []string{"agent-scan"}); err != nil {
		t.Fatalf("EnsureLabels returned error for already_exists 422: %v", err)
	}
}

func TestReopen(t *testing.T) {
	f, c := newFake(t)
	if err := c.Reopen(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if f.patched[7]["state"] != "open" {
		t.Fatalf("patched = %v", f.patched)
	}
}
