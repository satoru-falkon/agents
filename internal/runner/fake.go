package runner

import (
	"context"
	"fmt"
)

// Fake pops Queue in order and records every request. Test-only.
type Fake struct {
	Queue []string
	Err   error
	Calls []RunRequest
}

func (f *Fake) Run(_ context.Context, req RunRequest) (RunResult, error) {
	f.Calls = append(f.Calls, req)
	if f.Err != nil {
		return RunResult{}, f.Err
	}
	if len(f.Queue) == 0 {
		return RunResult{}, fmt.Errorf("fake runner: queue empty")
	}
	out := f.Queue[0]
	f.Queue = f.Queue[1:]
	return RunResult{RawOutput: out, Model: req.Model}, nil
}
