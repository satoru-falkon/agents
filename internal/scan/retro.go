package scan

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

func Retrospective(ctx context.Context, triage runner.Runner, triageModel string, st *store.Store,
	deploymentDir, agent, profile, notes string, maxBytes int, gitCommit bool) error {

	fps, err := st.ListRetroPending(agent)
	if err != nil {
		return err
	}
	if len(fps) == 0 && strings.TrimSpace(notes) == "" {
		return nil
	}
	skillPath := filepath.Join(deploymentDir, "skills", agent, "SKILL.md")
	oldContent := ""
	if b, err := os.ReadFile(skillPath); err == nil {
		oldContent = string(b)
	}

	var b strings.Builder
	b.WriteString("You maintain the accumulated scanning knowledge (a skill file) for a code-scanning agent.\n\n")
	b.WriteString("## The agent's profile\n" + profile + "\n\n")
	b.WriteString("## Current skill file\n" + oldContent + "\n\n")
	if len(fps) > 0 {
		b.WriteString("## Findings the humans rejected as FALSE POSITIVES since the last update\n")
		for _, f := range fps {
			fmt.Fprintf(&b, "- [%s] %s — evidence was: %s\n", f.Category, f.Title, f.Evidence)
		}
		b.WriteString("\n")
	}
	if notes != "" {
		b.WriteString("## Notes from the latest scan (dead ends, observations)\n" + notes + "\n\n")
	}
	fmt.Fprintf(&b, `Rewrite the COMPLETE skill file. Preserve still-valid knowledge, integrate the new lessons
(especially rules that would have prevented each false positive), remove nothing without reason,
and stay under %d bytes. Output only markdown between BEGIN_AGENTS_SKILL and END_AGENTS_SKILL.`, maxBytes)

	res, err := triage.Run(ctx, runner.RunRequest{Prompt: b.String(), Model: triageModel, Timeout: 10 * time.Minute})
	if err != nil {
		return err
	}
	content, err := runner.ExtractMarked(res.RawOutput, runner.SkillBegin, runner.SkillEnd)
	if err != nil {
		return err
	}
	if len(content) > maxBytes {
		cut := strings.LastIndex(content[:maxBytes], "\n")
		if cut < 0 {
			cut = maxBytes
		}
		content = content[:cut]
	}
	if err := os.MkdirAll(filepath.Dir(skillPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(skillPath, []byte(content), 0o644); err != nil {
		return err
	}
	diff := unifiedDiff(oldContent, content)
	if _, err := st.AddSkillRevision(agent, content, diff, "retrospective"); err != nil {
		return err
	}
	if err := st.ClearRetroPending(agent); err != nil {
		return err
	}
	if gitCommit {
		rel, _ := filepath.Rel(deploymentDir, skillPath)
		for _, args := range [][]string{
			{"-c", "user.name=agents", "-c", "user.email=agents@noreply.local", "add", rel},
			{"-c", "user.name=agents", "-c", "user.email=agents@noreply.local", "commit", "-m", "agents: update " + agent + " skill", "--", rel},
		} {
			cmd := exec.CommandContext(ctx, "git", args...)
			cmd.Dir = deploymentDir
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "skill git %v: %v: %s\n", args, err, out)
				break
			}
		}
	}
	return nil
}

// unifiedDiff shells out to `git diff --no-index`, which exits 1 when files
// differ — that is success here.
func unifiedDiff(old, new string) string {
	dir, err := os.MkdirTemp("", "agents-diff-*")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	a, b := filepath.Join(dir, "old"), filepath.Join(dir, "new")
	os.WriteFile(a, []byte(old), 0o644)
	os.WriteFile(b, []byte(new), 0o644)
	out, _ := exec.Command("git", "diff", "--no-index", "--", a, b).CombinedOutput()
	return string(out)
}
