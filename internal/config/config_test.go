package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	fsys := os.DirFS(src)
	if err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		targetPath := filepath.Join(dst, path)
		if d.IsDir() {
			return os.MkdirAll(targetPath, 0755)
		}
		content, err := os.ReadFile(filepath.Join(src, path))
		if err != nil {
			return err
		}
		return os.WriteFile(targetPath, content, 0644)
	}); err != nil {
		t.Fatal(err)
	}
}

func rewrite(t *testing.T, path, old, new string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Replace(string(b), old, new, 1)
	if err := os.WriteFile(path, []byte(s), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadBasic(t *testing.T) {
	d, err := Load(filepath.Join("testdata", "basic"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Config.Repo.GitHub != "acme/webapp" {
		t.Fatalf("repo = %q", d.Config.Repo.GitHub)
	}
	agents := d.Config.ResolvedAgents()
	if len(agents) != 1 {
		t.Fatalf("agents = %d", len(agents))
	}
	a := agents[0]
	if a.Runner != "opencode" || a.Model != "provider/cheap-model" || a.Timeout != 20*time.Minute {
		t.Fatalf("defaults not applied: %+v", a)
	}
}

func TestLoadRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"repo":`, `"typo_key": 1, "repo":`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("want unknown field error, got %v", err)
	}
}

func TestValidateMissingProfile(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), "agents/security.md", "agents/missing.md")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("want profile error, got %v", err)
	}
}

func TestValidateBadCron(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), "0 6,18 * * *", "not a cron")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "cron") {
		t.Fatalf("want cron error, got %v", err)
	}
}

func TestFallbackResolution(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)

	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	agents := d.Config.ResolvedAgents()
	if agents[0].FallbackRunner != "claude" || agents[0].FallbackModel != "provider/fallback-model" {
		t.Fatalf("fallback not resolved from defaults: %+v", agents[0])
	}

	// Agent-level override wins.
	rewrite(t, filepath.Join(dir, "config.json"),
		`{ "name": "security", "profile": "agents/security.md", "schedule_group": "regular" }`,
		`{ "name": "security", "profile": "agents/security.md", "schedule_group": "regular", "fallback_runner": "opencode", "fallback_model": "provider/other" }`)
	d2, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	agents2 := d2.Config.ResolvedAgents()
	if agents2[0].FallbackRunner != "opencode" || agents2[0].FallbackModel != "provider/other" {
		t.Fatalf("agent-level fallback override not applied: %+v", agents2[0])
	}
}

func TestValidateFallbackRunnerUnknown(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"fallback_runner": "claude"`, `"fallback_runner": "ghost"`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "fallback") {
		t.Fatalf("want fallback runner error, got %v", err)
	}
}

func TestValidateFallbackModelRequired(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"fallback_model": "provider/fallback-model"`, `"fallback_model": ""`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "fallback_model") {
		t.Fatalf("want fallback_model error, got %v", err)
	}
}

func TestValidateRepoPathOrCloneURL(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"clone_url": "https://github.com/acme/webapp.git", `, "")
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "repo.path or repo.clone_url") {
		t.Fatalf("want repo.path or repo.clone_url error, got %v", err)
	}

	dir2 := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir2)
	rewrite(t, filepath.Join(dir2, "config.json"), `"clone_url": "https://github.com/acme/webapp.git"`, `"path": "/some/repo"`)
	if _, err := Load(dir2); err != nil {
		t.Fatalf("expected load to succeed with repo.path set, got %v", err)
	}
}

func TestValidateEmptyIssueLabelsRejected(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"issue_labels": ["agent-scan"]`, `"issue_labels": []`)
	if _, err := Load(dir); err == nil || !strings.Contains(err.Error(), "issue_labels") {
		t.Fatalf("want issue_labels error, got %v", err)
	}
}

func TestValidateNumericDefaultsApplied(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"timeout_minutes": 20, `, "")
	rewrite(t, filepath.Join(dir, "config.json"), `"max_findings_per_agent_per_run": 10`, `"max_findings_per_agent_per_run": 0`)
	rewrite(t, filepath.Join(dir, "config.json"), `"max_bytes": 32768`, `"max_bytes": 0`)

	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d.Config.Defaults.TimeoutMinutes != 20 {
		t.Fatalf("defaults.timeout_minutes = %d, want 20", d.Config.Defaults.TimeoutMinutes)
	}
	if d.Config.Scan.MaxFindingsPerAgentPerRun != 10 {
		t.Fatalf("scan.max_findings_per_agent_per_run = %d, want 10", d.Config.Scan.MaxFindingsPerAgentPerRun)
	}
	if d.Config.Skills.MaxBytes != 32768 {
		t.Fatalf("skills.max_bytes = %d, want 32768", d.Config.Skills.MaxBytes)
	}
	agents := d.Config.ResolvedAgents()
	if agents[0].Timeout != 20*time.Minute {
		t.Fatalf("resolved agent timeout = %v, want 20m", agents[0].Timeout)
	}
}

func TestValidateDashboardDefaultsAppliedWhenSectionOmitted(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"),
		`"dashboard": { "host": "127.0.0.1", "port": 46180, "origin": "http://127.0.0.1:46180", "session_ttl_hours": 24, "cookie_secure": false },`,
		"")

	d, err := Load(dir)
	if err != nil {
		t.Fatalf("expected load to succeed with the dashboard section omitted, got %v", err)
	}
	dashCfg := d.Config.Dashboard
	if dashCfg.Host != "127.0.0.1" {
		t.Fatalf("dashboard.host = %q, want 127.0.0.1", dashCfg.Host)
	}
	if dashCfg.SessionTTLHours != 24 {
		t.Fatalf("dashboard.session_ttl_hours = %d, want 24 (a 0 here creates instantly-expired sessions)", dashCfg.SessionTTLHours)
	}
	if dashCfg.Port != 46180 {
		t.Fatalf("dashboard.port = %d, want 46180", dashCfg.Port)
	}
	if dashCfg.Origin != "http://127.0.0.1:46180" {
		t.Fatalf("dashboard.origin = %q, want http://127.0.0.1:46180", dashCfg.Origin)
	}
	if dashCfg.CookieSecure {
		t.Fatalf("dashboard.cookie_secure = true, want false (zero value)")
	}
}

func TestValidateDashboardOriginDefaultFollowsPort(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"),
		`"dashboard": { "host": "127.0.0.1", "port": 46180, "origin": "http://127.0.0.1:46180", "session_ttl_hours": 24, "cookie_secure": false },`,
		`"dashboard": { "port": 9000 },`)

	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d.Config.Dashboard.Port != 9000 {
		t.Fatalf("dashboard.port = %d, want 9000 (explicit value preserved)", d.Config.Dashboard.Port)
	}
	if d.Config.Dashboard.Origin != "http://127.0.0.1:9000" {
		t.Fatalf("dashboard.origin = %q, want http://127.0.0.1:9000 (derived from the explicit port)", d.Config.Dashboard.Origin)
	}
}

func TestValidateGitHubSyncIntervalDefault(t *testing.T) {
	dir := t.TempDir()
	copyDir(t, filepath.Join("testdata", "basic"), dir)
	rewrite(t, filepath.Join(dir, "config.json"), `"sync_interval_minutes": 15`, `"sync_interval_minutes": 0`)

	d, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d.Config.GitHub.SyncIntervalMinutes != 15 {
		t.Fatalf("github.sync_interval_minutes = %d, want 15", d.Config.GitHub.SyncIntervalMinutes)
	}
}

func TestFetchEnabledDefault(t *testing.T) {
	var r RepoConfig
	if !r.FetchEnabled() {
		t.Fatal("expected FetchEnabled() true when fetch is absent")
	}
	f := false
	r.Fetch = &f
	if r.FetchEnabled() {
		t.Fatal("expected FetchEnabled() false when fetch is false")
	}
}
