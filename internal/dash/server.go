package dash

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/sched"
	"github.com/satoru-falkon/agents/internal/store"
)

//go:embed static/*.css static/*.js
var staticFS embed.FS

// Server is the daemon's dashboard HTTP server: login/session handling, the
// read-only views over the scan store, and the operator actions (trigger/
// pause/resume/cancel, finding status, skill rollback) in actions.go.
type Server struct {
	st   *store.Store
	dep  *config.Deployment
	sc   *sched.Sched
	auth *Auth
	hub  *sseHub

	// shutdown is closed by ListenAndServe right before it calls
	// httpSrv.Shutdown, so every open handleEvents stream (which otherwise
	// blocks forever on its request context, only canceled by the client
	// disconnecting) observes it and returns immediately instead of making
	// Shutdown wait out its whole timeout for a connection that was never
	// going to close on its own.
	shutdown chan struct{}

	httpSrv *http.Server
}

// New builds a Server bound to st/dep/sc. It does not open a listening
// socket; call ListenAndServe for that.
func New(st *store.Store, dep *config.Deployment, sc *sched.Sched) (*Server, error) {
	if st == nil {
		return nil, errors.New("dash.New: store is required")
	}
	if dep == nil {
		return nil, errors.New("dash.New: deployment is required")
	}
	return &Server{
		st:       st,
		dep:      dep,
		sc:       sc,
		auth:     &Auth{St: st, Cfg: dep.Config.Dashboard},
		hub:      newSSEHub(),
		shutdown: make(chan struct{}),
	}, nil
}

// Handler returns the full route table wrapped in the security-header and
// (for protected routes) auth middleware chain.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Unauthenticated routes.
	mux.HandleFunc("/login", s.auth.HandleLogin)
	mux.Handle("/static/", http.FileServer(http.FS(staticFS)))

	// Authenticated routes: session resolution first, then (for POSTs)
	// CSRF checking.
	mux.Handle("/logout", s.auth.Middleware(s.auth.RequireCSRF(http.HandlerFunc(s.auth.HandleLogout))))

	protected := http.NewServeMux()
	protected.HandleFunc("GET /{$}", s.handleRuns)
	protected.HandleFunc("GET /runs/{id}", s.handleRun)
	protected.HandleFunc("GET /jobs", s.handleJobs)
	protected.HandleFunc("GET /jobs/{issue}", s.handleJob)
	protected.HandleFunc("GET /findings", s.handleFindings)
	protected.HandleFunc("GET /skills", s.handleSkills)
	protected.HandleFunc("GET /skills/{agent}", s.handleSkill)
	protected.HandleFunc("GET /config", s.handleConfig)
	protected.HandleFunc("GET /audit", s.handleAudit)
	protected.HandleFunc("GET /events", s.handleEvents)
	mux.Handle("/", s.auth.Middleware(protected))

	// Operator actions (Task 8): POSTs, so every route additionally goes
	// through RequireCSRF. Registered directly on the top-level mux (rather
	// than folded into `protected`) since Go's http.ServeMux dispatches the
	// most specific pattern regardless of registration order, so these
	// method+path-specific patterns take precedence over protected's "/"
	// catch-all without needing a particular mux nesting.
	actions := s.auth.RequireCSRF
	mux.Handle("POST /actions/scan", s.auth.Middleware(actions(http.HandlerFunc(s.handleTriggerScan))))
	mux.Handle("POST /actions/pause", s.auth.Middleware(actions(http.HandlerFunc(s.handlePause))))
	mux.Handle("POST /actions/resume", s.auth.Middleware(actions(http.HandlerFunc(s.handleResume))))
	mux.Handle("POST /actions/cancel", s.auth.Middleware(actions(http.HandlerFunc(s.handleCancel))))
	mux.Handle("POST /findings/{fp}/status", s.auth.Middleware(actions(http.HandlerFunc(s.handleFindingStatus))))
	mux.Handle("POST /skills/{agent}/rollback", s.auth.Middleware(actions(http.HandlerFunc(s.handleSkillRollback))))

	return securityHeaders(mux)
}

// securityHeaders sets a fixed, restrictive header set on every response:
// no external assets are ever loaded, so a strict CSP is safe.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// ListenAndServe binds cfg.Dashboard.Host:Port and serves until ctx is
// done, then shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := fmt.Sprintf("%s:%d", s.dep.Config.Dashboard.Host, s.dep.Config.Dashboard.Port)
	s.httpSrv = &http.Server{
		Addr:    addr,
		Handler: s.Handler(),
	}

	// The Watcher goroutine's lifetime is tied to ctx directly (not to the
	// http.Server), so it stops on the same signal that starts graceful
	// shutdown below, whichever branch of the select gets there first.
	go s.watchForChanges(ctx)

	errCh := make(chan error, 1)
	go func() {
		if err := s.httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		// Unblock every open /events stream before asking http.Server to
		// shut down: handleEvents otherwise only returns when its request
		// context is canceled, which Shutdown does not do for a connection
		// it considers active, so a single open SSE client would make
		// Shutdown block for the full 10s below every time.
		close(s.shutdown)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err := s.httpSrv.Shutdown(shutdownCtx)
		if err != nil && errors.Is(err, context.DeadlineExceeded) {
			// Shutdown still timed out (e.g. a handler wedged on something
			// other than the shutdown signal above): force-close remaining
			// connections rather than propagate a deadline error up as a
			// process failure — the process is stopping either way, and
			// this is a clean stop, not an error.
			_ = s.httpSrv.Close()
			return nil
		}
		return err
	case err := <-errCh:
		return err
	}
}
