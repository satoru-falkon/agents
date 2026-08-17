package dash

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"testing"
	"time"
)

// freePort asks the OS for an ephemeral port, closes the probing listener,
// and returns the port number. There's an inherent (tiny) race between
// closing this listener and the caller binding the same port, but it's the
// standard way to get a real, concrete port for a test that (unlike the
// rest of this package's tests) needs to exercise the real
// Server.ListenAndServe rather than httptest.NewServer.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// waitForListening polls addr until a TCP connection succeeds or deadline
// elapses, so the test doesn't race the ListenAndServe goroutine's call to
// net.Listen.
func waitForListening(t *testing.T, addr string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("server never started listening on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestListenAndServeShutsDownPromptlyWithOpenEventsStream is the regression
// test for the SSE-vs-graceful-shutdown bug: handleEvents used to only
// return when its request context was canceled, which httpSrv.Shutdown does
// not do for a connection it considers active. That meant a single open
// /events stream made ListenAndServe block for the full 10s shutdown
// timeout on every stop. With the shutdown-channel fix, an open stream must
// not delay shutdown at all: ListenAndServe(ctx) should return nil well
// under that timeout once ctx is canceled.
func TestListenAndServeShutsDownPromptlyWithOpenEventsStream(t *testing.T) {
	dep := testDeployment(t)
	dep.Config.Dashboard.Port = freePort(t)
	srv, _ := newTestDashServer(t, dep)

	addr := fmt.Sprintf("%s:%d", dep.Config.Dashboard.Host, dep.Config.Dashboard.Port)
	base := "http://" + addr

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ListenAndServe(ctx)
	}()

	waitForListening(t, addr, 2*time.Second)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}

	loginResp, err := client.PostForm(base+"/login", url.Values{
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

	// Open /events and leave it open: this is the connection that, before
	// the fix, would have kept ListenAndServe's Shutdown call blocked for
	// its whole timeout.
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	eventsResp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer eventsResp.Body.Close()
	if eventsResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events status = %d, want 200", eventsResp.StatusCode)
	}
	buf := make([]byte, 64)
	n, err := eventsResp.Body.Read(buf)
	if err != nil || n == 0 {
		t.Fatalf("expected to read the initial SSE comment, got n=%d err=%v", n, err)
	}

	start := time.Now()
	cancel()

	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("ListenAndServe returned %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed >= 2*time.Second {
			t.Fatalf("ListenAndServe took %v to return with an open /events stream, want <2s", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListenAndServe did not return within 5s of ctx cancellation (the 10s Shutdown timeout was likely hit)")
	}
}
