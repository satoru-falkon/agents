package dash

import (
	"bufio"
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestEventsStreamBroadcastsOnStoreChange drives the whole Watcher/hub/
// handler pipeline over a real loopback connection: it logs in, opens
// /events with a cancellable request context, reads the initial comment,
// mutates the store (inserts a run), and asserts a `changed` event arrives
// within 5s. A real net/http.Client (rather than httptest.NewRecorder) is
// required here because the handler blocks in a streaming loop — a
// ResponseRecorder only exposes its buffered body after the handler
// returns, which never happens while the stream is open.
func TestEventsStreamBroadcastsOnStoreChange(t *testing.T) {
	dep := testDeployment(t)
	srv, st := newTestDashServer(t, dep)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// The Watcher goroutine is normally started by ListenAndServe; drive it
	// directly here so the test controls its lifetime independent of the
	// httptest server's.
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	go srv.watchForChanges(watchCtx)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	loginResp, err := client.PostForm(ts.URL+"/login", url.Values{
		"username": {"alice"},
		"password": {testPassword},
	})
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want 200 (redirect to / followed)", loginResp.StatusCode)
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	defer cancelReq()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	scanner := bufio.NewScanner(resp.Body)
	if !scanner.Scan() {
		t.Fatalf("stream closed before the initial comment: %v", scanner.Err())
	}
	if !strings.Contains(scanner.Text(), "hello") {
		t.Fatalf("first line = %q, want the initial hello comment", scanner.Text())
	}

	if _, err := st.CreateRun("regular", "diff"); err != nil {
		t.Fatal(err)
	}

	type scanResult struct {
		gotChanged bool
		err        error
	}
	done := make(chan scanResult, 1)
	go func() {
		for scanner.Scan() {
			if strings.HasPrefix(scanner.Text(), "event: changed") {
				done <- scanResult{gotChanged: true}
				return
			}
		}
		done <- scanResult{err: scanner.Err()}
	}()

	select {
	case r := <-done:
		if !r.gotChanged {
			t.Fatalf("stream ended without a changed event: %v", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not receive a changed event within 5s of the store mutation")
	}
}

// TestEventsRequiresAuth pins that /events is registered behind the
// protected mux: an unauthenticated request must get 401 (not a redirect,
// which would be meaningless for an EventSource client), matching
// wantsAPIResponse's special-case for this path.
func TestEventsRequiresAuth(t *testing.T) {
	dep := testDeployment(t)
	srv, _ := newTestDashServer(t, dep)

	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}
