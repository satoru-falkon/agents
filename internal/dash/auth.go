// Package dash implements the daemon's dashboard: authentication, session
// management, and (in later tasks) the read-only web UI.
package dash

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"html/template"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/store"
)

// sessionCookieName is the cookie carrying the raw (unhashed) session
// token. Only its SHA-256 hash is ever persisted.
const sessionCookieName = "agents_session"

// maxLoginFailures is the number of failed login attempts from a single IP
// that trip the rate limiter.
const maxLoginFailures = 5

// loginBlockDuration is how long a rate-limited IP is blocked for.
const loginBlockDuration = 60 * time.Second

// rateLimitEntryTTL bounds how long a per-IP failure-counter entry can sit
// idle before it's swept from the map, so an attacker (or a flaky client)
// hammering distinct/spoofed source IPs can't grow it without bound.
const rateLimitEntryTTL = 10 * time.Minute

// dummyPasswordHash is a valid Argon2id encoding checked (and discarded)
// when a login is attempted against an unknown username, so the unknown-
// user and wrong-password paths cost the same amount of CPU time and don't
// leak account existence via response latency.
var dummyPasswordHash = func() string {
	h, err := HashPassword("dashboard-timing-safety-dummy-password")
	if err != nil {
		// HashPassword only errors on passwords under 12 characters; the
		// constant above is fixed and well over that, so this is
		// unreachable.
		panic(err)
	}
	return h
}()

//go:embed templates/*.html
var templateFS embed.FS

// loadTemplates parses every template in the embedded templates directory.
// It globs templates/*.html so later tasks can add files to the same
// directory without touching this loader.
func loadTemplates() (*template.Template, error) {
	return template.ParseFS(templateFS, "templates/*.html")
}

var (
	tmplOnce  sync.Once
	tmplCache *template.Template
	tmplErr   error
)

// templates returns the parsed template set, loading it once on first use.
func templates() (*template.Template, error) {
	tmplOnce.Do(func() {
		tmplCache, tmplErr = loadTemplates()
	})
	return tmplCache, tmplErr
}

// Auth implements dashboard login, logout, session resolution, and CSRF
// protection.
type Auth struct {
	St  *store.Store
	Cfg config.DashboardConfig

	mu       sync.Mutex
	failures map[string]*loginFailures
}

// loginFailures tracks consecutive failed login attempts from one IP.
type loginFailures struct {
	count    int
	until    time.Time // zero until the IP is blocked
	lastSeen time.Time // last failure timestamp; drives the sweep in recordFailure
}

// sessionCtxKey is the unexported context key under which the resolved
// *store.Session is stored by Middleware.
type sessionCtxKey struct{}

// SessionFrom returns the session attached to ctx by Middleware, or nil if
// the request is unauthenticated (or Middleware was never applied).
func SessionFrom(ctx context.Context) *store.Session {
	sess, _ := ctx.Value(sessionCtxKey{}).(*store.Session)
	return sess
}

// HandleLogin serves the login form (GET) and processes credentials
// (POST).
func (a *Auth) HandleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		a.renderLogin(w, http.StatusOK, "")
	case http.MethodPost:
		a.handleLoginPost(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *Auth) renderLogin(w http.ResponseWriter, status int, errMsg string) {
	tmpl, err := templates()
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = tmpl.ExecuteTemplate(w, "login.html", struct{ Error string }{errMsg})
}

func (a *Auth) handleLoginPost(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	if a.rateLimited(ip) {
		http.Error(w, "too many attempts, try again later", http.StatusTooManyRequests)
		return
	}

	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	username := r.FormValue("username")
	password := r.FormValue("password")

	adminID, hash, err := a.St.GetAdmin(username)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if hash == "" {
		// Unknown username: still pay the Argon2id cost against a fixed
		// dummy hash so this path takes the same time as a wrong-password
		// rejection below, and reject either way.
		VerifyPassword(password, dummyPasswordHash)
		a.recordFailure(ip)
		a.renderLogin(w, http.StatusUnauthorized, "Invalid username or password.")
		return
	}
	if !VerifyPassword(password, hash) {
		a.recordFailure(ip)
		a.renderLogin(w, http.StatusUnauthorized, "Invalid username or password.")
		return
	}

	a.clearFailures(ip)

	// Retention: sweep expired sessions now that credentials are verified,
	// before creating a new one. This runs after auth (not at the top of
	// the handler) so a blocked or always-failing IP can't drive unbounded
	// DELETE traffic against the session table.
	_, _ = a.St.PruneSessions()

	tokenRaw, err := randomBytes(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	csrfRaw, err := randomBytes(32)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	csrfToken := hex.EncodeToString(csrfRaw)
	tokenHash := sha256Hex(tokenRaw)

	ttl := time.Duration(a.Cfg.SessionTTLHours) * time.Hour
	expiresAt := time.Now().UTC().Add(ttl)
	if err := a.St.CreateSession(tokenHash, adminID, csrfToken, expiresAt); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    base64.StdEncoding.EncodeToString(tokenRaw),
		Path:     "/",
		MaxAge:   int(ttl.Seconds()),
		HttpOnly: true,
		Secure:   a.Cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})

	_ = a.St.AddAudit(username, "login", "")

	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// HandleLogout deletes the current session, clears the cookie, and audits
// the action. It must run behind Middleware (to resolve the session) and
// RequireCSRF (to validate the CSRF token).
func (a *Auth) HandleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess := SessionFrom(r.Context())
	if sess == nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}

	if err := a.St.DeleteSession(sess.TokenHash); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   a.Cfg.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})

	_ = a.St.AddAudit(sess.Username, "logout", "")

	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// Middleware resolves the session cookie (if any) and stores it in the
// request context for SessionFrom. Unauthenticated page requests are
// redirected to /login; unauthenticated API-shaped requests (POSTs,
// /events, or any request accepting text/event-stream) get a 401 instead,
// since a redirect would be meaningless there.
func (a *Auth) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sess := a.sessionFromRequest(r)
		if sess == nil {
			if wantsAPIResponse(r) {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		ctx := context.WithValue(r.Context(), sessionCtxKey{}, sess)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func wantsAPIResponse(r *http.Request) bool {
	if r.Method == http.MethodPost {
		return true
	}
	if r.URL.Path == "/events" {
		return true
	}
	if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		return true
	}
	return false
}

func (a *Auth) sessionFromRequest(r *http.Request) *store.Session {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(c.Value)
	if err != nil {
		return nil
	}
	sess, err := a.St.GetSession(sha256Hex(raw))
	if err != nil || sess == nil {
		return nil
	}
	return sess
}

// RequireCSRF checks, for POST requests, that the form field "csrf" matches
// the authenticated session's CSRF token, and — when the request carries an
// Origin header — that it equals Cfg.Origin. It must run behind Middleware
// so a session is present in the request context. Violations are audited
// as csrf_reject and rejected with 403.
func (a *Auth) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}

		sess := SessionFrom(r.Context())
		if sess == nil {
			a.rejectCSRF(w, "")
			return
		}
		if err := r.ParseForm(); err != nil {
			a.rejectCSRF(w, sess.Username)
			return
		}
		token := r.FormValue("csrf")
		if token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(sess.CSRFToken)) != 1 {
			a.rejectCSRF(w, sess.Username)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && origin != a.Cfg.Origin {
			a.rejectCSRF(w, sess.Username)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *Auth) rejectCSRF(w http.ResponseWriter, username string) {
	_ = a.St.AddAudit(username, "csrf_reject", "")
	http.Error(w, "forbidden", http.StatusForbidden)
}

// --- login rate limiting ---

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (a *Auth) rateLimited(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.failures[ip]
	if !ok {
		return false
	}
	return !e.until.IsZero() && time.Now().Before(e.until)
}

func (a *Auth) recordFailure(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failures == nil {
		a.failures = make(map[string]*loginFailures)
	}
	now := time.Now()
	a.sweepStaleFailuresLocked(now)

	e, ok := a.failures[ip]
	if !ok {
		e = &loginFailures{}
		a.failures[ip] = e
	}
	e.lastSeen = now
	if !e.until.IsZero() && !now.Before(e.until) {
		// The block window has fully elapsed: start counting fresh rather
		// than re-blocking on the very next failure.
		e.count = 0
		e.until = time.Time{}
	}
	e.count++
	if e.count >= maxLoginFailures {
		e.until = now.Add(loginBlockDuration)
	}
}

// sweepStaleFailuresLocked drops failure-counter entries that have been
// idle longer than rateLimitEntryTTL, so the map can't grow without bound
// for always-failing (or spoofed) source IPs. Callers must hold a.mu.
func (a *Auth) sweepStaleFailuresLocked(now time.Time) {
	for ip, e := range a.failures {
		if now.Sub(e.lastSeen) > rateLimitEntryTTL {
			delete(a.failures, ip)
		}
	}
}

func (a *Auth) clearFailures(ip string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.failures, ip)
}

// --- token helpers ---

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
