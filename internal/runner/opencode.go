package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

type opencodeRunner struct{ command string }

func NewOpencode(command string) Runner { return &opencodeRunner{command} }

func (r *opencodeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "run", "--model", req.Model, req.Prompt)
	cmd.Dir = req.WorkDir
	if req.ReadOnly {
		cmd.Env = append(os.Environ(),
			`OPENCODE_CONFIG_CONTENT={"snapshot":false,"permission":{"edit":"deny","bash":"deny","webfetch":"deny","external_directory":"deny"}}`)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) // kill the whole group
	}
	cmd.WaitDelay = 2 * time.Second // backstop: force-close pipes if anything survives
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
