package scan

import (
	"strings"
	"testing"
)

func TestBuildScanPrompt(t *testing.T) {
	p := BuildScanPrompt(PromptInput{
		Profile:     "You are a security reviewer.",
		Skill:       "Skip vendored code under third_party/.",
		Scope:       "diff",
		ScopeFiles:  []string{"server/export.go", "server/auth.go"},
		MaxFindings: 10,
	})
	for _, want := range []string{
		"You are a security reviewer.",
		"Skip vendored code under third_party/.",
		"server/export.go",
		"BEGIN_AGENTS_JSON",
		"END_AGENTS_JSON",
		"fingerprint_hint",
		"read-only",
		"at most 10",
		"notes",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestBuildScanPromptFullScopeOmitsFileList(t *testing.T) {
	p := BuildScanPrompt(PromptInput{Profile: "x", Scope: "full", MaxFindings: 5})
	if strings.Contains(p, "changed files") {
		t.Error("full scope must not mention changed files")
	}
	if !strings.Contains(p, "entire repository") {
		t.Error("full scope must instruct whole-tree review")
	}
}

func TestBuildScanPromptDiffWithNoFiles(t *testing.T) {
	p := BuildScanPrompt(PromptInput{Profile: "x", Scope: "diff", MaxFindings: 5})
	if !strings.Contains(p, "No files changed") {
		t.Error("diff scope with no files must mention 'No files changed'")
	}
	if strings.Contains(p, "entire repository") {
		t.Error("diff scope with no files must not say 'entire repository'")
	}
}
