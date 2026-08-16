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

// Server is the daemon's dashboard HTTP server: login/session handling plus
// the read-only views over the scan store. Operator actions (Task 8) are
// added to the same route table later.
type Server struct {
	st   *store.Store
	dep  *config.Deployment
	sc   *sched.Sched
	auth *Auth
	hub  *sseHub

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
		st:   st,
		dep:  dep,
		sc:   sc,
		auth: &Auth{St: st, Cfg: dep.Config.Dashboard},
		hub:  newSSEHub(),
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
	protected.HandleFunc("GET /findings", s.handleFindings)
	protected.HandleFunc("GET /skills", s.handleSkills)
	protected.HandleFunc("GET /skills/{agent}", s.handleSkill)
	protected.HandleFunc("GET /config", s.handleConfig)
	protected.HandleFunc("GET /audit", s.handleAudit)
	protected.HandleFunc("GET /events", s.handleEvents)
	mux.Handle("/", s.auth.Middleware(protected))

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
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.httpSrv.Shutdown(shutdownCtx)
	case err := <-errCh:
		return err
	}
}
