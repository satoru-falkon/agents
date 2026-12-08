package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func workConfig(dir string) Config {
	return Config{
		Repo:    RepoConfig{GitHub: "owner/repo", Path: dir, BaseBranch: "main"},
		GitHub:  GitHubConfig{TokenEnv: "TOKEN", IssueLabels: []string{"agent-scan"}},
		Runners: map[string]RunnerCmd{"opencode": {Command: "opencode"}},
		Defaults: Defaults{
			Runner: "opencode", Model: "some/model", TimeoutMinutes: 20,
		},
		Triage: Triage{Runner: "opencode"},
		Modes: ModesConfig{Work: &WorkConfig{
			Enabled:            true,
			ValidationCommands: []string{"make check"},
			Profiles: []WorkProfile{{
				ID: "product-manager", File: "agents/product-manager.md",
				Phases: []string{"triage"},
			}},
		}},
	}
}

func writeProfile(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "agents", "product-manager.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("Act as the product manager."), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestWorkModeValidWithoutScanAgents(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	if err := c.Validate(dir); err != nil {
		t.Fatalf("validate: %v", err)
	}
	if !c.WorkEnabled() || c.ScanEnabled() {
		t.Fatalf("work=%v scan=%v", c.WorkEnabled(), c.ScanEnabled())
	}
	w := c.Work()
	if w.QueueLabel != "agent:ready" || w.InProgressLabel != "agent:in-progress" {
		t.Fatalf("defaults not applied: %+v", w)
	}
	if w.PollMinutes != 5 || w.BranchPrefix != "agent/issue-" {
		t.Fatalf("defaults not applied: %+v", w)
	}
	if w.ReviewTimeoutMinutes != 20 || w.PlanReviewProfiles != 3 || w.ChangeReviewProfiles != 1 {
		t.Fatalf("review defaults not applied: %+v", w)
	}
	if w.PlanMaxBytes != 32768 || w.PlanMaxLines != 120 {
		t.Fatalf("plan cap default = %d/%d, want 32768/120", w.PlanMaxBytes, w.PlanMaxLines)
	}
}

func TestWorkModeRequiresValidationCommand(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().ValidationCommands = nil
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "validation_commands") {
		t.Fatalf("want validation_commands error, got %v", err)
	}
}

func TestWorkModeRequiresTriageProfile(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Profiles[0].Phases = []string{"plan_review"}
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "triage profile") {
		t.Fatalf("want triage profile error, got %v", err)
	}
}

func TestWorkModeChecksProfileFile(t *testing.T) {
	dir := t.TempDir()
	c := workConfig(dir)
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "product-manager") {
		t.Fatalf("want missing profile error, got %v", err)
	}
}

func TestStageModelsValidation(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Models = map[string]string{"planning": "provider/strong"}
	if err := c.Validate(dir); err != nil {
		t.Fatalf("valid models rejected: %v", err)
	}
	c.Work().Models = map[string]string{"bogus": "provider/model"}
	if err := c.Validate(dir); err == nil || !strings.Contains(err.Error(), "unknown stage") {
		t.Fatalf("want unknown stage error, got %v", err)
	}
	c.Work().Models = map[string]string{"planning": " "}
	if err := c.Validate(dir); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("want empty model error, got %v", err)
	}
}

func TestEscalationDefaults(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Escalation = &EscalationConfig{Enabled: true, PlanningModel: "mini/medium"}
	c.Work().ModelFallbacks = map[string]string{"planning": "paid/max"}
	if err := c.Validate(dir); err != nil {
		t.Fatalf("validate: %v", err)
	}
	esc := c.Work().Escalation
	if esc.ReviewModel != "mini/medium" || esc.PlanBytes != 12000 || esc.Criteria != 6 || esc.Files != 8 {
		t.Fatalf("escalation defaults not applied: %+v", esc)
	}
	if c.Work().LimitCooldownMinutes != 300 {
		t.Fatalf("limit cooldown = %d, want 300", c.Work().LimitCooldownMinutes)
	}
}

func TestEscalationRequiresPlanningModel(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Escalation = &EscalationConfig{Enabled: true}
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "planning_model") {
		t.Fatalf("want planning_model error, got %v", err)
	}
}

func TestModelFallbackRejectsUnknownStage(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().ModelFallbacks = map[string]string{"bogus": "paid/max"}
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "unknown stage") {
		t.Fatalf("want unknown stage error, got %v", err)
	}
}

func TestRetrospectiveDefaults(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Retrospective = &RetrospectiveConfig{Enabled: true}
	if err := c.Validate(dir); err != nil {
		t.Fatalf("validate: %v", err)
	}
	r := c.Work().Retrospective
	if r.Label != "agent-improvement" || r.MaxIssues != 2 || r.TimeoutMinutes != 10 {
		t.Fatalf("retrospective defaults not applied: %+v", r)
	}
}

func TestRetrospectivePromptMustExist(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Retrospective = &RetrospectiveConfig{Enabled: true, Prompt: "missing.md"}
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "retrospective.prompt") {
		t.Fatalf("want missing retrospective prompt error, got %v", err)
	}
}

func TestWorkModeRejectsBadRegex(t *testing.T) {
	dir := t.TempDir()
	writeProfile(t, dir)
	c := workConfig(dir)
	c.Work().Profiles[0].When = []string{"("}
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "bad when regex") {
		t.Fatalf("want regex error, got %v", err)
	}
}

func TestEmptyDeploymentIsRejected(t *testing.T) {
	dir := t.TempDir()
	c := workConfig(dir)
	c.Modes.Work = nil
	c.Agents = nil
	err := c.Validate(dir)
	if err == nil || !strings.Contains(err.Error(), "nothing to do") {
		t.Fatalf("want nothing-to-do error, got %v", err)
	}
}
