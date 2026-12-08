package runner

import (
	"context"
	"errors"
	"time"
)

type RunRequest struct {
	Prompt  string
	Model   string
	WorkDir string
	Timeout time.Duration
	// ReadOnly asks the runner to deny file edits and shell commands. Runners
	// that cannot enforce it (claude) may ignore it; every work-mode planning
	// step also verifies the worktree fingerprint did not change.
	ReadOnly bool
}

type RunResult struct {
	RawOutput string
	Model     string
}

type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// LimitError marks a provider usage/rate limit. The work loop pauses instead
// of parking every remaining ticket as broken.
type LimitError struct {
	Message string
}

func (e *LimitError) Error() string { return e.Message }

func IsLimit(err error) bool {
	var limit *LimitError
	return errors.As(err, &limit)
}

// SpawnError marks a failure that happened before the agent could run: the
// command could not be forked/executed, or the prompt could not be passed to
// it. It says nothing about the ticket, so work mode retries it once with a
// compacted prompt instead of parking the ticket as broken.
type SpawnError struct {
	Bytes int
	Err   error
}

func (e *SpawnError) Error() string { return "spawn agent: " + e.Err.Error() }
func (e *SpawnError) Unwrap() error { return e.Err }

func IsSpawn(err error) bool {
	var spawn *SpawnError
	return errors.As(err, &spawn)
}
