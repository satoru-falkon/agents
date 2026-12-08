package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

type claudeRunner struct{ command string }

func NewClaude(command string) Runner { return &claudeRunner{command} }

func (r *claudeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "-p", "--model", req.Model, "--output-format", "json")
	cmd.Dir = req.WorkDir
	cmd.Stdin = strings.NewReader(req.Prompt)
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
		if isSpawnFailure(err) {
			return RunResult{}, &SpawnError{Bytes: len(req.Prompt), Err: fmt.Errorf("%w: %s", err, truncate(string(out), 2000))}
		}
		return RunResult{}, fmt.Errorf("claude: %w: %s", err, truncate(string(out), 2000))
	}
	raw := string(out)
	var envelope struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	// The stub/CLI prints argv lines before the JSON in tests; find the JSON object.
	if i := strings.Index(raw, "{"); i >= 0 {
		if json.Unmarshal([]byte(raw[i:]), &envelope) == nil {
			// Check is_error first, independent of result content
			if envelope.IsError {
				msg := envelope.Result
				if msg == "" {
					msg = truncate(raw, 2000)
				}
				return RunResult{}, fmt.Errorf("claude reported error: %s", truncate(msg, 2000))
			}
			// Only use result if no error and result is non-empty
			if envelope.Result != "" {
				raw = envelope.Result
			}
		}
	}
	return RunResult{RawOutput: raw, Model: req.Model}, nil
}
