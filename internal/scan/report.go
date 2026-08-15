package scan

import (
	"bytes"
	"encoding/json"
	"fmt"
)

type FileRef struct {
	Path string `json:"path"`
	Line int    `json:"line,omitempty"`
}

type Finding struct {
	Title           string    `json:"title"`
	Severity        string    `json:"severity"`
	Category        string    `json:"category"`
	Files           []FileRef `json:"files"`
	Evidence        string    `json:"evidence"`
	Recommendation  string    `json:"recommendation"`
	FingerprintHint string    `json:"fingerprint_hint"`
}

type AgentReport struct {
	Findings []Finding `json:"findings"`
	Notes    string    `json:"notes"`
}

var severities = map[string]bool{"critical": true, "high": true, "medium": true, "low": true}

func ParseReport(data []byte) (*AgentReport, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var r AgentReport
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("report JSON: %w", err)
	}
	for i, f := range r.Findings {
		switch {
		case f.Title == "":
			return nil, fmt.Errorf("finding %d: empty title", i)
		case !severities[f.Severity]:
			return nil, fmt.Errorf("finding %d: severity must be critical|high|medium|low, got %q", i, f.Severity)
		case f.Category == "":
			return nil, fmt.Errorf("finding %d: empty category", i)
		case len(f.Files) == 0:
			return nil, fmt.Errorf("finding %d: at least one file with a path required", i)
		case f.FingerprintHint == "":
			return nil, fmt.Errorf("finding %d: empty fingerprint_hint", i)
		}
		// Validate that all file entries have non-empty paths
		for j, file := range f.Files {
			if file.Path == "" {
				return nil, fmt.Errorf("finding %d: file %d has empty path", i, j)
			}
		}
	}
	return &r, nil
}
