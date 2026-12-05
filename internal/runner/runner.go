package runner

import (
	"context"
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
