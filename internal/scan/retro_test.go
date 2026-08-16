package scan

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

// gitIn runs git in the given directory with test identity env vars.
// It fails the test on error and returns combined output.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func TestRetrospectiveWritesSkillAndRevision(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	s.InsertFinding(&store.Finding{Fingerprint: "fp1", Agent: "security", Category: "c",
		Title: "false alarm about generated code", Severity: "low", FilesJSON: "[]",
		Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingStatus("fp1", "false_positive", "github")

	dir := t.TempDir()
	triage := &runner.Fake{Queue: []string{
		"BEGIN_AGENTS_SKILL\n# Learned\n- generated code under gen/ is not a finding\nEND_AGENTS_SKILL"}}

	err := Retrospective(context.Background(), triage, "m", s, dir, "security",
		"profile text", "searched X, nothing", 32768, false)
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(dir, "skills", "security", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "generated code under gen/") {
		t.Fatalf("skill = %q", content)
	}
	rev, stored, _ := s.LatestSkillRevision("security")
	if rev != 1 || stored != string(content) {
		t.Fatalf("revision %d content mismatch", rev)
	}
	if pend, _ := s.ListRetroPending("security"); len(pend) != 0 {
		t.Fatal("retro pending not cleared")
	}
	// The prompt must have carried the FP and the notes to the model.
	prompt := triage.Calls[0].Prompt
	for _, want := range []string{"false alarm about generated code", "searched X, nothing", "profile text"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("retro prompt missing %q", want)
		}
	}
}

func TestRetrospectiveSkipsWhenNothingToLearn(t *testing.T) {
	s := testStore(t)
	triage := &runner.Fake{} // empty queue: any call would error
	if err := Retrospective(context.Background(), triage, "m", s, t.TempDir(),
		"security", "profile", "", 32768, false); err != nil {
		t.Fatal(err)
	}
	if len(triage.Calls) != 0 {
		t.Fatal("model called with nothing to learn")
	}
}

func TestRetrospectiveEnforcesMaxBytes(t *testing.T) {
	s := testStore(t)
	big := strings.Repeat("line of learned knowledge\n", 100)
	triage := &runner.Fake{Queue: []string{"BEGIN_AGENTS_SKILL\n" + big + "END_AGENTS_SKILL"}}
	dir := t.TempDir()
	if err := Retrospective(context.Background(), triage, "m", s, dir,
		"security", "p", "some notes", 200, false); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(dir, "skills", "security", "SKILL.md"))
	if len(content) > 200 {
		t.Fatalf("skill exceeds cap: %d bytes", len(content))
	}
}

func TestRetrospectiveTruncateAtFirstNewline(t *testing.T) {
	s := testStore(t)
	// Skill content with very short first line, followed by long line exceeding maxBytes.
	// The first (only) newline inside the cap is at byte 2, should truncate there.
	skillContent := "hi\n" + strings.Repeat("x", 500)
	triage := &runner.Fake{Queue: []string{
		"BEGIN_AGENTS_SKILL\n" + skillContent + "\nEND_AGENTS_SKILL"}}
	dir := t.TempDir()
	if err := Retrospective(context.Background(), triage, "m", s, dir,
		"security", "p", "notes", 10, false); err != nil {
		t.Fatal(err)
	}
	content, _ := os.ReadFile(filepath.Join(dir, "skills", "security", "SKILL.md"))
	if len(content) > 10 {
		t.Fatalf("skill exceeds cap: %d bytes (content: %q)", len(content), string(content))
	}
	// Truncation should preserve the short line and newline.
	if !strings.Contains(string(content), "hi") {
		t.Fatalf("truncation at newline failed; got %q", string(content))
	}
}

func TestRetrospectiveGitCommits(t *testing.T) {
	s := testStore(t)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-b", "main") // helper: run git with test identity env

	// Simulate an operator with an unrelated staged file at commit time; the
	// skill commit must be pathspec-limited and must not sweep it in.
	stagedPath := filepath.Join(dir, "staged.txt")
	if err := os.WriteFile(stagedPath, []byte("operator work in progress"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, dir, "add", "staged.txt")

	triage := &runner.Fake{Queue: []string{"BEGIN_AGENTS_SKILL\nnew knowledge\nEND_AGENTS_SKILL"}}
	if err := Retrospective(context.Background(), triage, "m", s, dir,
		"security", "p", "notes", 32768, true); err != nil {
		t.Fatal(err)
	}
	out := gitIn(t, dir, "log", "--oneline")
	if !strings.Contains(out, "agents: update security skill") {
		t.Fatalf("log = %q", out)
	}

	status := gitIn(t, dir, "status", "--porcelain")
	if !strings.Contains(status, "A  staged.txt") {
		t.Fatalf("expected staged.txt to remain staged-but-uncommitted, status = %q", status)
	}

	names := gitIn(t, dir, "show", "--name-only", "--pretty=format:", "HEAD")
	names = strings.TrimSpace(names)
	if names != filepath.Join("skills", "security", "SKILL.md") {
		t.Fatalf("HEAD should only touch the skill file, got %q", names)
	}
}
