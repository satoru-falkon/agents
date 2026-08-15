package scan

import (
	"fmt"
	"strings"
)

type PromptInput struct {
	Profile     string
	Skill       string
	Scope       string
	ScopeFiles  []string
	MaxFindings int
}

const reportContract = `Report your result as JSON between the markers BEGIN_AGENTS_JSON and END_AGENTS_JSON, exactly this shape:
BEGIN_AGENTS_JSON
{"findings": [{"title": "...", "severity": "critical|high|medium|low", "category": "kebab-case-stable-category", "files": [{"path": "relative/path", "line": 1}], "evidence": "exact code and why it is a problem", "recommendation": "what to change", "fingerprint_hint": "one stable phrase identifying this finding independent of line numbers"}], "notes": "searches you tried that found nothing, and observations for improving future scans"}
END_AGENTS_JSON
Rules: report at most %d findings; only concrete, evidenced problems (no speculation, no style nits); the "notes" field is required, use "" if empty.`

func BuildScanPrompt(in PromptInput) string {
	var b strings.Builder
	b.WriteString(in.Profile)
	b.WriteString("\n\n")
	if in.Skill != "" {
		b.WriteString("## Learned knowledge from previous scans (follow it)\n")
		b.WriteString(in.Skill)
		b.WriteString("\n\n")
	}
	b.WriteString("## Scope\n")
	if in.Scope == "diff" {
		if len(in.ScopeFiles) > 0 {
			b.WriteString("Focus on these recently changed files (you may read any file for context, but findings must be grounded in this list):\n")
			for _, f := range in.ScopeFiles {
				fmt.Fprintf(&b, "- %s\n", f)
			}
		} else {
			b.WriteString("No files changed in this scan window. Only report findings if the learned knowledge above directs you to re-verify something specific; otherwise return an empty findings list.\n")
		}
	} else {
		b.WriteString("Review the entire repository.\n")
	}
	b.WriteString("\nThe checkout is read-only: do not modify, create, or delete any file.\n\n")
	fmt.Fprintf(&b, reportContract, in.MaxFindings)
	return b.String()
}
