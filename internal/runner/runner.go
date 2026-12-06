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
