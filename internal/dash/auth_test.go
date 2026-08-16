package dash

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/store"
)

const testPassword = "correct-horse-battery-staple"

func newTestAuth(t *testing.T) (*Auth, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "agents.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	hash, err := HashPassword(testPassword)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.CreateAdmin("alice", hash); err != nil {
		t.Fatal(err)
	}
	cfg := config.DashboardConfig{
		Origin:          "https://dash.example.com",
		SessionTTLHours: 8,
		CookieSecure:    false,
	}
	return &Auth{St: st, Cfg: cfg}, st
}

// login performs a real POST /login and returns the response and, on
// success, the session cookie.
func login(a *Auth, username, password string) (*httptest.ResponseRecorder, *http.Cookie) {
	form := strings.NewReader("username=" + username + "&password=" + password)
	req := httptest.NewRequest(http.MethodPost, "/login", form)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, req)
	resp := rec.Result()
	for _, c := range resp.Cookies() {
		if c.Name == sessionCookieName {
			return rec, c
		}
	}
	return rec, nil
}

func TestHandleLoginGetRendersForm(t *testing.T) {
	a, _ := newTestAuth(t)
	req := httptest.NewRequest(http.MethodGet, "/login", nil)
	rec := httptest.NewRecorder()
	a.HandleLogin(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `name="username"`) {
		t.Fatalf("body missing username field: %s", body)
	}
}

func TestHandleLoginWrongPassword(t *testing.T) {
	a, _ := newTestAuth(t)
	rec, cookie := login(a, "alice", "totally-wrong-password")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if cookie != nil {
		t.Fatal("wrong password set a session cookie")
	}
}

func TestHandleLoginUnknownUser(t *testing.T) {
	a, _ := newTestAuth(t)
	rec, _ := login(a, "nobody", "whatever-password")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestHandleLoginRateLimitAfterFiveFailures(t *testing.T) {
	a, _ := newTestAuth(t)
	for i := 0; i < 5; i++ {
		rec, _ := login(a, "alice", "wrong-password-here")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, rec.Code)
		}
	}
	// 6th attempt, even with the CORRECT password, must be rate limited.
	rec, cookie := login(a, "alice", testPassword)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", rec.Code)
	}
	if cookie != nil {
		t.Fatal("rate-limited login set a session cookie")
	}
}

func TestHandleLoginSuccessResetsFailureCounter(t *testing.T) {
	a, _ := newTestAuth(t)
	for i := 0; i < 4; i++ {
		rec, _ := login(a, "alice", "wrong-password-here")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status = %d, want 401", i+1, rec.Code)
		}
	}
	rec, cookie := login(a, "alice", testPassword)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if cookie == nil {
		t.Fatal("successful login did not set a session cookie")
	}
	// Failures below the threshold, so a subsequent wrong attempt is a
	// plain 401, not a 429.
	rec2, _ := login(a, "alice", "wrong-password-here")
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("status after reset = %d, want 401 (counter should have reset)", rec2.Code)
	}
}

func TestHandleLoginSuccessSetsCookieAndRedirects(t *testing.T) {
	a, st := newTestAuth(t)
	rec, cookie := login(a, "alice", testPassword)
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("Location = %q, want /", loc)
	}
	if cookie == nil {
		t.Fatal("no session cookie set")
	}
	if !cookie.HttpOnly {
		t.Fatal("cookie not HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Fatalf("cookie SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Fatalf("cookie Path = %q, want /", cookie.Path)
	}
	if cookie.Secure {
		t.Fatal("cookie Secure = true, want false (CookieSecure false in cfg)")
	}
	if cookie.MaxAge != 8*3600 {
		t.Fatalf("cookie MaxAge = %d, want %d", cookie.MaxAge, 8*3600)
	}

	entries, err := st.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Admin == "alice" && e.Action == "login" {
			found = true
		}
	}
	if !found {
		t.Fatal("no login audit entry recorded")
	}
}

func TestHandleLoginCookieSecureFollowsConfig(t *testing.T) {
	a, _ := newTestAuth(t)
	a.Cfg.CookieSecure = true
	_, cookie := login(a, "alice", testPassword)
	if cookie == nil {
		t.Fatal("no session cookie set")
	}
	if !cookie.Secure {
		t.Fatal("cookie Secure = false, want true (CookieSecure true in cfg)")
	}
}

func TestMiddlewareAuthenticatedRequestSetsSession(t *testing.T) {
	a, _ := newTestAuth(t)
	_, cookie := login(a, "alice", testPassword)
	if cookie == nil {
		t.Fatal("login did not set a cookie")
	}

	var gotUsername string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := SessionFrom(r.Context())
		if sess != nil {
			gotUsername = sess.Username
		}
		w.WriteHeader(http.StatusOK)
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if gotUsername != "alice" {
		t.Fatalf("SessionFrom username = %q, want alice", gotUsername)
	}
}

func TestMiddlewareUnauthenticatedPageRedirects(t *testing.T) {
	a, _ := newTestAuth(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not run for unauthenticated request")
	})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
}

func TestMiddlewareUnauthenticatedPostReturns401(t *testing.T) {
	a, _ := newTestAuth(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not run for unauthenticated request")
	})
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	rec := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
}

func TestMiddlewareUnauthenticatedEventStreamReturns401(t *testing.T) {
	a, _ := newTestAuth(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not run for unauthenticated request")
	})

	req := httptest.NewRequest(http.MethodGet, "/events", nil)
	rec := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("/events status = %d, want 401", rec.Code)
	}

	req2 := httptest.NewRequest(http.MethodGet, "/somewhere", nil)
	req2.Header.Set("Accept", "text/event-stream")
	rec2 := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusUnauthorized {
		t.Fatalf("Accept: text/event-stream status = %d, want 401", rec2.Code)
	}
}

// authedRequest builds a POST request carrying a valid session cookie,
// running it through Middleware so SessionFrom works downstream.
func authedPost(a *Auth, cookie *http.Cookie, target, body string, headers map[string]string, next http.Handler) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	a.Middleware(a.RequireCSRF(next)).ServeHTTP(rec, req)
	return rec
}

func TestRequireCSRFMissingTokenForbidden(t *testing.T) {
	a, st := newTestAuth(t)
	_, cookie := login(a, "alice", testPassword)
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true })

	rec := authedPost(a, cookie, "/logout", "", nil, next)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
	if called {
		t.Fatal("next handler ran despite missing csrf token")
	}

	entries, err := st.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Action == "csrf_reject" {
			found = true
		}
	}
	if !found {
		t.Fatal("no csrf_reject audit entry recorded")
	}
}

func TestRequireCSRFWrongOriginForbidden(t *testing.T) {
	a, _ := newTestAuth(t)
	_, cookie := login(a, "alice", testPassword)
	sess, err := a.St.GetSession(sha256Hex(mustDecodeCookie(t, cookie.Value)))
	if err != nil || sess == nil {
		t.Fatalf("failed to look up session: %v", err)
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not run for wrong-origin request")
	})

	body := "csrf=" + sess.CSRFToken
	rec := authedPost(a, cookie, "/logout", body, map[string]string{"Origin": "https://evil.example.com"}, next)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestRequireCSRFValidPasses(t *testing.T) {
	a, _ := newTestAuth(t)
	_, cookie := login(a, "alice", testPassword)
	sess, err := a.St.GetSession(sha256Hex(mustDecodeCookie(t, cookie.Value)))
	if err != nil || sess == nil {
		t.Fatalf("failed to look up session: %v", err)
	}
	called := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	})

	body := "csrf=" + sess.CSRFToken
	rec := authedPost(a, cookie, "/logout", body, map[string]string{"Origin": a.Cfg.Origin}, next)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !called {
		t.Fatal("next handler did not run for valid csrf+origin")
	}
}

func TestHandleLogoutDeletesSessionAndClearsCookie(t *testing.T) {
	a, st := newTestAuth(t)
	_, cookie := login(a, "alice", testPassword)
	sess, err := a.St.GetSession(sha256Hex(mustDecodeCookie(t, cookie.Value)))
	if err != nil || sess == nil {
		t.Fatalf("failed to look up session: %v", err)
	}

	body := "csrf=" + sess.CSRFToken
	req := httptest.NewRequest(http.MethodPost, "/logout", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	a.Middleware(a.RequireCSRF(http.HandlerFunc(a.HandleLogout))).ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther && rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want redirect", rec.Code)
	}

	// Session must be gone from the store.
	remaining, err := st.GetSession(sha256Hex(mustDecodeCookie(t, cookie.Value)))
	if err != nil {
		t.Fatal(err)
	}
	if remaining != nil {
		t.Fatal("session still present after logout")
	}

	// Cookie-clearing response should carry a Set-Cookie that expires it.
	cleared := false
	for _, c := range rec.Result().Cookies() {
		if c.Name == sessionCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("logout response did not clear the session cookie")
	}

	entries, err := st.ListAudit(10)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range entries {
		if e.Admin == "alice" && e.Action == "logout" {
			found = true
		}
	}
	if !found {
		t.Fatal("no logout audit entry recorded")
	}

	// Subsequent request with the same (now-deleted) cookie is
	// unauthenticated and redirected to /login.
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("next handler should not run after logout")
	})
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.AddCookie(cookie)
	rec2 := httptest.NewRecorder()
	a.Middleware(next).ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec2.Code)
	}
	if loc := rec2.Header().Get("Location"); loc != "/login" {
		t.Fatalf("Location = %q, want /login", loc)
	}
}

func mustDecodeCookie(t *testing.T, value string) []byte {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(value)
	if err != nil {
		t.Fatalf("decode cookie value: %v", err)
	}
	return raw
}

func TestSessionFromAbsentReturnsNil(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if sess := SessionFrom(req.Context()); sess != nil {
		t.Fatalf("SessionFrom on bare context = %+v, want nil", sess)
	}
}

// --- security-review follow-ups ---

func TestDummyPasswordHashIsValidEncoding(t *testing.T) {
	// The unknown-username timing-safety path verifies against this
	// constant; it must be a real, checkable Argon2id hash (not a
	// shortcut placeholder) or it wouldn't cost the same as a genuine
	// verification.
	if !VerifyPassword("dashboard-timing-safety-dummy-password", dummyPasswordHash) {
		t.Fatal("dummyPasswordHash does not verify against its own plaintext")
	}
}

func TestPruneSessionsRunsOnlyAfterCredentialVerification(t *testing.T) {
	a, st := newTestAuth(t)
	adminID, _, err := st.GetAdmin("alice")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().UTC().Add(-1 * time.Hour)
	if err := st.CreateSession("expired-tok", adminID, "csrf-x", past); err != nil {
		t.Fatal(err)
	}
	countExpired := func() int {
		t.Helper()
		var n int
		if err := st.DB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE token_hash = 'expired-tok'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A failed login must NOT prune sessions: otherwise a blocked or
	// always-failing IP could drive unbounded DELETE traffic.
	rec, _ := login(a, "alice", "wrong-password-here")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if countExpired() != 1 {
		t.Fatal("expired session was pruned by a failed login attempt")
	}

	// A successful login prunes it (after credentials are verified, before
	// the new session is created).
	rec2, cookie := login(a, "alice", testPassword)
	if rec2.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303", rec2.Code)
	}
	if cookie == nil {
		t.Fatal("no session cookie set")
	}
	if countExpired() != 0 {
		t.Fatal("expired session was not pruned after a successful login")
	}
}

func TestRateLimiterSweepsStaleEntries(t *testing.T) {
	a, _ := newTestAuth(t)
	a.mu.Lock()
	a.failures = map[string]*loginFailures{
		"10.0.0.1": {count: 5, lastSeen: time.Now().Add(-rateLimitEntryTTL - time.Minute)},
	}
	a.mu.Unlock()

	// A failure from an unrelated IP should trigger the lazy sweep and
	// evict the stale entry, while still recording its own.
	a.recordFailure("10.0.0.2")

	a.mu.Lock()
	_, staleStillThere := a.failures["10.0.0.1"]
	_, newEntryRecorded := a.failures["10.0.0.2"]
	a.mu.Unlock()
	if staleStillThere {
		t.Fatal("stale rate-limit entry was not swept")
	}
	if !newEntryRecorded {
		t.Fatal("new IP's failure was not recorded")
	}
}

func TestRateLimitCounterDecaysAfterBlockWindowElapses(t *testing.T) {
	a, _ := newTestAuth(t)
	ip := "10.9.9.9"
	a.mu.Lock()
	a.failures = map[string]*loginFailures{
		ip: {count: maxLoginFailures, until: time.Now().Add(-time.Second), lastSeen: time.Now()},
	}
	a.mu.Unlock()

	if a.rateLimited(ip) {
		t.Fatal("rateLimited = true, want false once the block window has elapsed")
	}

	// The next failure should start counting from 1, not immediately
	// re-block on a single post-window attempt.
	a.recordFailure(ip)

	a.mu.Lock()
	e := a.failures[ip]
	a.mu.Unlock()
	if e == nil {
		t.Fatal("entry missing after recordFailure")
	}
	if e.count != 1 {
		t.Fatalf("count = %d, want 1 (counter should have reset)", e.count)
	}
	if !e.until.IsZero() {
		t.Fatalf("until = %v, want zero (must not re-block on a single post-window failure)", e.until)
	}
	if a.rateLimited(ip) {
		t.Fatal("rateLimited = true after a single post-window failure, want false")
	}
}
