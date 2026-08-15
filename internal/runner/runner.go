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
}

type RunResult struct {
	RawOutput string
	Model     string
}

type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}
