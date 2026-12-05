package dash

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// pollInterval is how often the Watcher polls the store for a changed
// stamp.
const pollInterval = 2 * time.Second

// pingInterval is how often an idle /events connection gets a comment-only
// keepalive, so intermediary proxies (and clients watching for a dead
// connection) don't time it out while nothing has actually changed.
const pingInterval = 25 * time.Second

// sseHub fans out "something changed" notifications to every open /events
// connection. Broadcasts are non-blocking: a subscriber whose buffered
// channel already holds an undelivered notification is skipped rather than
// blocking the broadcaster (the Watcher's poll loop) on one slow reader.
type sseHub struct {
	mu   sync.Mutex
	subs map[chan struct{}]bool
}

func newSSEHub() *sseHub {
	return &sseHub{subs: make(map[chan struct{}]bool)}
}

// subscribe registers a new subscriber and returns its notification
// channel. Callers must call unsubscribe (typically via defer) when done,
// or the channel leaks in the hub forever.
func (h *sseHub) subscribe() chan struct{} {
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	h.subs[ch] = true
	h.mu.Unlock()
	return ch
}

func (h *sseHub) unsubscribe(ch chan struct{}) {
	h.mu.Lock()
	delete(h.subs, ch)
	h.mu.Unlock()
}

func (h *sseHub) broadcast() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- struct{}{}:
		default:
			// Slow subscriber hasn't drained the last notification yet;
			// skip it instead of blocking here.
		}
	}
}

// changeStamp is a cheap fingerprint of "has anything worth reloading a
// dashboard page for changed", computed from aggregate queries: the newest
// run, whether any run is still in flight, the newest agent run and its most
// recent finish time, the most recently touched finding, and the work jobs /
// job events. Watcher polls this every pollInterval and broadcasts to the hub
// whenever it differs from the previous poll.
type changeStamp struct {
	maxRunID            int64
	unfinishedRuns      int64
	maxAgentRunID       int64
	maxAgentRunFinished string
	maxFindingUpdated   string
	maxJobUpdated       string
	maxJobEventID       int64
}

// computeChangeStamp runs the five queries described on changeStamp. Each
// is a single cheap aggregate over an indexed/small table, so polling every
// pollInterval is not a meaningful load concern.
func (s *Server) computeChangeStamp() (changeStamp, error) {
	var st changeStamp
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM runs`).Scan(&st.maxRunID); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COUNT(*) FROM runs WHERE finished_at IS NULL`).Scan(&st.unfinishedRuns); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM agent_runs`).Scan(&st.maxAgentRunID); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(finished_at), '') FROM agent_runs`).Scan(&st.maxAgentRunFinished); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(updated_at), '') FROM findings`).Scan(&st.maxFindingUpdated); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(updated_at), '') FROM jobs`).Scan(&st.maxJobUpdated); err != nil {
		return changeStamp{}, err
	}
	if err := s.st.DB.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM job_events`).Scan(&st.maxJobEventID); err != nil {
		return changeStamp{}, err
	}
	return st, nil
}

// watchForChanges is the Watcher goroutine. It polls computeChangeStamp
// every pollInterval and broadcasts a `changed` event to every /events
// subscriber whenever the stamp moves. The baseline stamp is established
// immediately on entry (rather than waiting for the first tick) so a
// mutation landing right after startup is caught by the first tick instead
// of being silently folded into the baseline. It returns when ctx is done;
// ListenAndServe starts it with the server's own context, so it stops
// exactly when the server does.
func (s *Server) watchForChanges(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	prev, err := s.computeChangeStamp()
	if err != nil {
		// Best effort: fall back to a zero baseline so the next successful
		// poll still has something to compare against and diagnostics
		// aren't stuck silent forever on a transient startup error.
		prev = changeStamp{}
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			cur, err := s.computeChangeStamp()
			if err != nil {
				// Transient DB error: try again next tick rather than
				// tearing down the watcher.
				continue
			}
			if cur != prev {
				s.hub.broadcast()
				prev = cur
			}
		}
	}
}

// handleEvents serves GET /events: a Server-Sent Events stream that emits
// `event: changed` whenever the Watcher observes a store mutation, plus a
// comment-only ping every pingInterval to keep the connection alive. It is
// mounted behind Auth.Middleware, which 401s an unauthenticated request to
// this exact path instead of redirecting it (see wantsAPIResponse) since a
// redirect is meaningless for an EventSource client.
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")

	rc := http.NewResponseController(w)

	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)

	if _, err := fmt.Fprint(w, ": hello\n\n"); err != nil {
		return
	}
	if err := rc.Flush(); err != nil {
		return
	}

	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			// Client disconnected: the deferred unsubscribe above removes
			// ch from the hub so it stops receiving broadcasts, and this
			// goroutine returns, so nothing leaks.
			return
		case <-s.shutdown:
			// Server is shutting down. r.Context() is not canceled by
			// httpSrv.Shutdown for a connection it considers active, so
			// without this case an open stream would never return on its
			// own and Shutdown would block for its full timeout waiting on
			// it. s.shutdown is closed once, right before Shutdown is
			// called, so every open stream observes it here and returns.
			return
		case <-ch:
			if _, err := fmt.Fprint(w, "event: changed\ndata: {}\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if err := rc.Flush(); err != nil {
				return
			}
		}
	}
}
