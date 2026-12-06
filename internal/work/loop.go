package work

import (
	"context"
	"time"

	"github.com/satoru-falkon/agents/internal/runner"
)

// Loop polls the queue forever, one issue at a time, and keeps going after a
// single issue fails so one bad ticket cannot stall the worker.
func (e *Engine) Loop(ctx context.Context, interval time.Duration) error {
	for {
		issue, err := e.RunOnce(ctx)
		if err != nil {
			if runner.IsLimit(err) {
				cooldown := time.Duration(e.cfg.LimitCooldownMinutes) * time.Minute
				e.logf("model usage limit; pausing for %s", cooldown)
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(cooldown):
				}
				continue
			}
			e.logf("poll failed: %v", err)
		} else if issue != nil {
			e.logf("#%d finished in state %s", issue.Number, e.currentState(issue.Number))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (e *Engine) currentState(issueNumber int) string {
	job, err := e.store.GetJob(issueNumber)
	if err != nil || job == nil {
		return "unknown"
	}
	return job.State
}

// SetValidationCommands replaces the deployment's validation commands for
// this process. It is used by `work --validate` to run a ticket-specific
// gate without editing the deployment config.
func (e *Engine) SetValidationCommands(commands []string) {
	e.cfg.ValidationCommands = commands
}

// ProcessIssue runs exactly one issue by number.
func (e *Engine) ProcessIssue(ctx context.Context, number int) error {
	issue, err := e.gh.GetIssue(ctx, number)
	if err != nil {
		return err
	}
	return e.Process(ctx, *issue)
}
