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
