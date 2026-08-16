// Package sched runs the cron scheduler that drives scan.Run on a schedule
// and keeps GitHub verdicts synced between scans.
package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/satoru-falkon/agents/internal/scan"
)

// ErrBusy is returned by Trigger when a scan is already active.
var ErrBusy = errors.New("a scan is already running")

const kvPausedKey = "scheduler_paused"

// Sched drives scan.Run on a cron schedule (one entry per schedule group)
// and polls GitHub for verdicts on a separate interval. It single-flights
// scans: only one scan.Run call may be active at a time.
type Sched struct {
	env *scan.Env

	mu     sync.Mutex
	active bool
	cancel context.CancelFunc // the active scan's cancel func; nil when idle
	wg     sync.WaitGroup
}

// New builds a Sched for env. Call Start to begin driving it.
func New(env *scan.Env) *Sched { return &Sched{env: env} }

// Start registers one cron entry per schedule group, starts the sync-poller
// ticker (github.sync_interval_minutes, floored to 1 minute), and runs an
// immediate verdict sync. It blocks until ctx is done, then stops the cron
// scheduler (no new ticks) and waits for any active scan to finish before
// returning.
func (s *Sched) Start(ctx context.Context) error {
	c := cron.New()
	for group, sc := range s.env.Dep.Config.Schedules {
		g := group
		if _, err := c.AddFunc(sc.Cron, func() { s.tick(g) }); err != nil {
			return fmt.Errorf("schedule %q: %w", g, err)
		}
	}
	c.Start()

	interval := time.Duration(s.env.Dep.Config.GitHub.SyncIntervalMinutes) * time.Minute
	if interval < time.Minute {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	s.syncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			<-c.Stop().Done()
			s.wg.Wait()
			return nil
		case <-ticker.C:
			s.syncOnce(ctx)
		}
	}
}

func (s *Sched) syncOnce(ctx context.Context) {
	labels := s.env.Dep.Config.GitHub.IssueLabels
	if len(labels) == 0 {
		return
	}
	if err := scan.SyncVerdicts(ctx, s.env.GH, s.env.Store, labels[0]); err != nil {
		fmt.Fprintf(os.Stderr, "verdict sync: %v\n", err)
	}
}

// tick is the cron callback for a schedule group: it fires Trigger with the
// group's configured scope from config, unless the scheduler is paused, in
// which case it records a skipped run itself (Trigger is never called, so
// Trigger's own busy-skip path can't fire).
func (s *Sched) tick(group string) {
	scope := s.env.Dep.Config.Schedules[group].Scope
	if s.Paused() {
		s.env.Store.RecordSkippedRun(group, scope, "scheduler paused")
		return
	}
	s.Trigger(group, scope) // Trigger itself records a skipped run on ErrBusy
}

// Trigger starts a scan for group/scope now, in a background goroutine, and
// returns immediately. It returns ErrBusy without starting anything if a
// scan is already active, after recording a skipped run so the attempt is
// visible in run history.
func (s *Sched) Trigger(group, scope string) error {
	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		s.env.Store.RecordSkippedRun(group, scope, "scan already active")
		return ErrBusy
	}
	s.active = true
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.active, s.cancel = false, nil
			s.mu.Unlock()
			cancel()
		}()
		if _, err := scan.Run(ctx, s.env, group, scope, ""); err != nil {
			fmt.Fprintf(os.Stderr, "scan %s: %v\n", group, err)
		}
	}()
	return nil
}

// CancelActive cancels the in-flight scan's context, if any. It is a no-op
// when no scan is active.
func (s *Sched) CancelActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

// Paused reports whether the scheduler is paused (kv key "scheduler_paused").
func (s *Sched) Paused() bool {
	v, _ := s.env.Store.KVGet(kvPausedKey)
	return v == "1"
}

// SetPaused sets the scheduler's paused state, persisted via kv so it
// survives a restart.
func (s *Sched) SetPaused(p bool) error {
	v := "0"
	if p {
		v = "1"
	}
	return s.env.Store.KVSet(kvPausedKey, v)
}
