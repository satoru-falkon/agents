package runner

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

type opencodeRunner struct{ command string }

func NewOpencode(command string) Runner { return &opencodeRunner{command} }

func (r *opencodeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	// The prompt goes over stdin: plans and diffs can exceed the kernel's
	// argv limit, and an E2BIG failure is indistinguishable from a dead model.
	cmd := exec.CommandContext(ctx, r.command, "run", "--model", req.Model)
	cmd.Stdin = strings.NewReader(req.Prompt)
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
		text := truncate(string(out), 2000)
		if isLimitText(text) {
			return RunResult{}, &LimitError{Message: "opencode: " + text}
		}
		return RunResult{}, fmt.Errorf("opencode: %w: %s", err, text)
	}
	return RunResult{RawOutput: string(out), Model: req.Model}, nil
}

func isLimitText(s string) bool {
	l := strings.ToLower(s)
	for _, marker := range []string{"usage limit", "rate limit", "quota", "5 hour usage"} {
		if strings.Contains(l, marker) {
			return true
		}
	}
	return false
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
