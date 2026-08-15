package runner

import (
	"context"
	"fmt"
	"os/exec"
)

type opencodeRunner struct{ command string }

func NewOpencode(command string) Runner { return &opencodeRunner{command} }

func (r *opencodeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "run", "--model", req.Model, req.Prompt)
	cmd.Dir = req.WorkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return RunResult{}, fmt.Errorf("opencode: %w: %s", err, truncate(string(out), 2000))
	}
	return RunResult{RawOutput: string(out), Model: req.Model}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
