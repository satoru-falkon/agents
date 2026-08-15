package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type claudeRunner struct{ command string }

func NewClaude(command string) Runner { return &claudeRunner{command} }

func (r *claudeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "-p", "--model", req.Model, "--output-format", "json")
	cmd.Dir = req.WorkDir
	cmd.Stdin = strings.NewReader(req.Prompt)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return RunResult{}, fmt.Errorf("claude: %w: %s", err, truncate(string(out), 2000))
	}
	raw := string(out)
	var envelope struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	// The stub/CLI prints argv lines before the JSON in tests; find the JSON object.
	if i := strings.Index(raw, "{"); i >= 0 {
		if json.Unmarshal([]byte(raw[i:]), &envelope) == nil && envelope.Result != "" {
			if envelope.IsError {
				return RunResult{}, fmt.Errorf("claude reported error: %s", truncate(envelope.Result, 2000))
			}
			raw = envelope.Result
		}
	}
	return RunResult{RawOutput: raw, Model: req.Model}, nil
}
