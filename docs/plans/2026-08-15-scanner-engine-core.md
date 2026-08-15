# Scanner Engine Core Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A working `agents scan --deployment <dir>` CLI that snapshots a repo, runs specialist AI agents via opencode/claude subprocesses, dedups findings, files GitHub issues, syncs false-positive verdicts back, and rewrites per-agent skill files.

**Architecture:** Single Go binary. All repo/domain specifics live in a deployment directory (config.json + agents/*.md + skills/). SQLite (pure-Go driver) persists runs and findings; fingerprints make dedup deterministic; a triage-model pass catches near-duplicates; GitHub close reasons feed a retrospective step that rewrites skill files.

**Tech Stack:** Go ≥1.23, `modernc.org/sqlite`, `robfig/cron/v3` (config validation only in this plan), stdlib everything else. External CLIs at runtime: `git`, plus `opencode` and/or `claude`.

**Spec:** `docs/specs/2026-08-15-scanner-engine-design.md`

## Global Constraints

- Module path: `github.com/satoru-falkon/agents`. Go ≥ 1.23.
- Allowed dependencies in this plan: `modernc.org/sqlite`, `github.com/robfig/cron/v3`. Nothing else.
- **Domain-clean rule:** no references to any real company, product, or private repository anywhere — code, tests, fixtures, examples, commit messages. Fixtures use `acme/webapp`-style names.
- Output markers: `BEGIN_AGENTS_JSON` / `END_AGENTS_JSON` (JSON payloads) and `BEGIN_AGENTS_SKILL` / `END_AGENTS_SKILL` (skill markdown).
- Severity enum: `critical | high | medium | low`. Finding status enum: `pending_file | filed | fixed | false_positive | duplicate | suppressed`.
- Issue labels: `agent-scan` (from config `github.issue_labels`), plus `agent:<name>` and `severity:<sev>`.
- Fingerprint = SHA-256 over `agent`, `category`, primary file path, normalized `fingerprint_hint`, joined with `\x1f`.
- Every commit message uses conventional-commit prefixes (`feat:`, `test:`, `docs:`, `chore:`).
- Run `gofmt` before every commit; all tests via `go test ./...`.

---

### Task 1: Module scaffold and config package

**Files:**
- Create: `go.mod`, `.gitignore`, `internal/config/config.go`, `internal/config/config_test.go`, `internal/config/testdata/basic/config.json`, `internal/config/testdata/basic/agents/security.md`

**Interfaces:**
- Produces: `config.Load(dir string) (*Deployment, error)`; `Deployment{Dir string; Config Config}`; `Config.ResolvedAgents() []ResolvedAgent`; `ResolvedAgent{Name, ProfilePath, Runner, Model, Group string; Timeout time.Duration}`; `Config.Validate(dir string) error`.

- [ ] **Step 1: Scaffold module**

```bash
cd /home/matias/coding/opensource/agents
go mod init github.com/satoru-falkon/agents
printf '/agents\n*.sqlite\n' > .gitignore
go get github.com/robfig/cron/v3 modernc.org/sqlite
```

- [ ] **Step 2: Write fixture and failing tests**

`internal/config/testdata/basic/config.json`:

```json
{
  "repo": { "github": "acme/webapp", "clone_url": "https://github.com/acme/webapp.git", "base_branch": "main" },
  "github": { "token_env": "AGENTS_GITHUB_TOKEN", "issue_labels": ["agent-scan"], "sync_interval_minutes": 15 },
  "runners": { "opencode": { "command": "opencode" }, "claude": { "command": "claude" } },
  "defaults": { "runner": "opencode", "model": "provider/cheap-model", "timeout_minutes": 20 },
  "triage": { "runner": "opencode", "model": "provider/strong-model" },
  "agents": [
    { "name": "security", "profile": "agents/security.md", "schedule_group": "regular" }
  ],
  "schedules": { "regular": { "cron": "0 6,18 * * *", "scope": "diff" } },
  "scan": { "max_parallel_agents": 3, "max_findings_per_agent_per_run": 10 },
  "skills": { "git_commit": false, "max_bytes": 32768 },
  "dashboard": { "host": "127.0.0.1", "port": 46180, "origin": "http://127.0.0.1:46180", "session_ttl_hours": 24, "cookie_secure": false },
  "retention": { "finished_run_days": 60 }
}
```

`internal/config/testdata/basic/agents/security.md`: `You are a security reviewer. Report only concrete, evidenced vulnerabilities.`

`internal/config/config_test.go`:

```go
package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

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
```

Add test helpers in the same file: `copyDir(t, src, dst)` walks `src` with `os.CopyFS(dst, os.DirFS(src))`; `rewrite(t, path, old, new)` reads the file, `strings.Replace(s, old, new, 1)`, writes it back. Both call `t.Helper()` and `t.Fatal` on error.

- [ ] **Step 3: Run tests to verify they fail**

Run: `go test ./internal/config/`
Expected: FAIL (package does not compile: `Load` undefined)

- [ ] **Step 4: Implement config.go**

```go
package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/robfig/cron/v3"
)

type Deployment struct {
	Dir    string
	Config Config
}

type Config struct {
	Repo      RepoConfig            `json:"repo"`
	GitHub    GitHubConfig          `json:"github"`
	Runners   map[string]RunnerCmd  `json:"runners"`
	Defaults  Defaults              `json:"defaults"`
	Triage    Triage                `json:"triage"`
	Agents    []Agent               `json:"agents"`
	Schedules map[string]Schedule   `json:"schedules"`
	Scan      ScanConfig            `json:"scan"`
	Skills    SkillsConfig          `json:"skills"`
	Dashboard DashboardConfig       `json:"dashboard"`
	Retention RetentionConfig       `json:"retention"`
}

type RepoConfig struct {
	GitHub     string `json:"github"`
	CloneURL   string `json:"clone_url"`
	BaseBranch string `json:"base_branch"`
}
type GitHubConfig struct {
	TokenEnv            string   `json:"token_env"`
	IssueLabels         []string `json:"issue_labels"`
	SyncIntervalMinutes int      `json:"sync_interval_minutes"`
}
type RunnerCmd struct {
	Command string `json:"command"`
}
type Defaults struct {
	Runner         string `json:"runner"`
	Model          string `json:"model"`
	TimeoutMinutes int    `json:"timeout_minutes"`
}
type Triage struct {
	Runner string `json:"runner"`
	Model  string `json:"model"`
}
type Agent struct {
	Name          string `json:"name"`
	Profile       string `json:"profile"`
	Runner        string `json:"runner"`
	Model         string `json:"model"`
	TimeoutMinutes int   `json:"timeout_minutes"`
	ScheduleGroup string `json:"schedule_group"`
}
type Schedule struct {
	Cron  string `json:"cron"`
	Scope string `json:"scope"`
}
type ScanConfig struct {
	MaxParallelAgents         int `json:"max_parallel_agents"`
	MaxFindingsPerAgentPerRun int `json:"max_findings_per_agent_per_run"`
}
type SkillsConfig struct {
	GitCommit bool `json:"git_commit"`
	MaxBytes  int  `json:"max_bytes"`
}
type DashboardConfig struct {
	Host            string `json:"host"`
	Port            int    `json:"port"`
	Origin          string `json:"origin"`
	SessionTTLHours int    `json:"session_ttl_hours"`
	CookieSecure    bool   `json:"cookie_secure"`
}
type RetentionConfig struct {
	FinishedRunDays int `json:"finished_run_days"`
}

type ResolvedAgent struct {
	Name        string
	ProfilePath string
	Runner      string
	Model       string
	Group       string
	Timeout     time.Duration
}

var nameRe = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
var repoRe = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)

func Load(dir string) (*Deployment, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("config.json: %w", err)
	}
	if err := c.Validate(dir); err != nil {
		return nil, err
	}
	return &Deployment{Dir: dir, Config: c}, nil
}

func (c *Config) Validate(dir string) error {
	if !repoRe.MatchString(c.Repo.GitHub) {
		return fmt.Errorf("repo.github must be owner/name, got %q", c.Repo.GitHub)
	}
	if c.Repo.BaseBranch == "" {
		c.Repo.BaseBranch = "main"
	}
	if c.Scan.MaxParallelAgents <= 0 {
		c.Scan.MaxParallelAgents = 3
	}
	if len(c.Agents) == 0 {
		return fmt.Errorf("agents: at least one agent required")
	}
	seen := map[string]bool{}
	for _, a := range c.Agents {
		if !nameRe.MatchString(a.Name) {
			return fmt.Errorf("agent name %q must be kebab-case", a.Name)
		}
		if seen[a.Name] {
			return fmt.Errorf("duplicate agent name %q", a.Name)
		}
		seen[a.Name] = true
		if _, err := os.Stat(filepath.Join(dir, a.Profile)); err != nil {
			return fmt.Errorf("agent %q: profile %q: %w", a.Name, a.Profile, err)
		}
		if _, ok := c.Schedules[a.ScheduleGroup]; !ok {
			return fmt.Errorf("agent %q: unknown schedule_group %q", a.Name, a.ScheduleGroup)
		}
		r := a.Runner
		if r == "" {
			r = c.Defaults.Runner
		}
		if _, ok := c.Runners[r]; !ok {
			return fmt.Errorf("agent %q: unknown runner %q", a.Name, r)
		}
	}
	for name, s := range c.Schedules {
		if _, err := cron.ParseStandard(s.Cron); err != nil {
			return fmt.Errorf("schedule %q: bad cron %q: %w", name, s.Cron, err)
		}
		if s.Scope != "diff" && s.Scope != "full" {
			return fmt.Errorf("schedule %q: scope must be diff or full", name)
		}
	}
	if _, ok := c.Runners[c.Triage.Runner]; !ok {
		return fmt.Errorf("triage: unknown runner %q", c.Triage.Runner)
	}
	return nil
}

func (c *Config) ResolvedAgents() []ResolvedAgent {
	out := make([]ResolvedAgent, 0, len(c.Agents))
	for _, a := range c.Agents {
		r := ResolvedAgent{Name: a.Name, ProfilePath: a.Profile, Runner: a.Runner,
			Model: a.Model, Group: a.ScheduleGroup,
			Timeout: time.Duration(a.TimeoutMinutes) * time.Minute}
		if r.Runner == "" {
			r.Runner = c.Defaults.Runner
		}
		if r.Model == "" {
			r.Model = c.Defaults.Model
		}
		if r.Timeout == 0 {
			r.Timeout = time.Duration(c.Defaults.TimeoutMinutes) * time.Minute
		}
		out = append(out, r)
	}
	return out
}
```

- [ ] **Step 5: Run tests, commit**

Run: `go test ./internal/config/` — Expected: PASS

```bash
git add go.mod go.sum .gitignore internal/config
git commit -m "feat: deployment config loading and validation"
```

---

### Task 2: Fingerprint package

**Files:**
- Create: `internal/fingerprint/fingerprint.go`, `internal/fingerprint/fingerprint_test.go`

**Interfaces:**
- Produces: `fingerprint.Normalize(hint string) string`; `fingerprint.Compute(agent, category, path, hint string) string` (64-char hex).

- [ ] **Step 1: Write failing tests**

```go
package fingerprint

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"Export handler builds  SQL":       "export handler builds sql",
		"leak at handler.go:118 in loop":   "leak at handler.go in loop",
		"cache key deadbeefdeadbeef stale":  "cache key stale",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComputeStable(t *testing.T) {
	a := Compute("security", "sql-injection", "server/export.go", "export handler builds SQL at export.go:118")
	b := Compute("security", "sql-injection", "server/export.go", "Export  handler builds SQL at export.go:200")
	if a != b {
		t.Fatal("line-number drift changed fingerprint")
	}
	if len(a) != 64 {
		t.Fatalf("len = %d", len(a))
	}
	if a == Compute("perf", "sql-injection", "server/export.go", "export handler builds SQL") {
		t.Fatal("agent must affect fingerprint")
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/fingerprint/` — Expected: FAIL (undefined: Normalize)

- [ ] **Step 3: Implement**

```go
package fingerprint

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
)

var (
	lineRef = regexp.MustCompile(`:\d+`)          // path.go:118 → path.go
	hexTok  = regexp.MustCompile(`\b[0-9a-f]{12,}\b`) // long hashes
	spaces  = regexp.MustCompile(`\s+`)
)

func Normalize(hint string) string {
	s := strings.ToLower(hint)
	s = lineRef.ReplaceAllString(s, "")
	s = hexTok.ReplaceAllString(s, "")
	s = spaces.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

func Compute(agent, category, path, hint string) string {
	h := sha256.Sum256([]byte(agent + "\x1f" + category + "\x1f" + path + "\x1f" + Normalize(hint)))
	return hex.EncodeToString(h[:])
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/fingerprint/` — Expected: PASS

```bash
git add internal/fingerprint
git commit -m "feat: stable finding fingerprints"
```

---

### Task 3: SQLite store, migrations, kv

**Files:**
- Create: `internal/store/store.go`, `internal/store/migrations/0001_init.sql`, `internal/store/store_test.go`

**Interfaces:**
- Produces: `store.Open(path string) (*Store, error)`; `(*Store).Close() error`; `(*Store).KVGet(k string) (string, error)` (empty string when absent); `(*Store).KVSet(k, v string) error`; exported `(*Store).DB *sql.DB` for later task queries.

- [ ] **Step 1: Write migration SQL**

`internal/store/migrations/0001_init.sql`:

```sql
CREATE TABLE runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  grp TEXT NOT NULL,
  scope TEXT NOT NULL,
  commit_sha TEXT NOT NULL DEFAULT '',
  state TEXT NOT NULL,
  error TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL,
  finished_at TEXT
);
CREATE TABLE agent_runs (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  run_id INTEGER NOT NULL REFERENCES runs(id),
  agent TEXT NOT NULL,
  state TEXT NOT NULL,
  model TEXT NOT NULL DEFAULT '',
  findings_count INTEGER NOT NULL DEFAULT 0,
  notes TEXT NOT NULL DEFAULT '',
  error TEXT NOT NULL DEFAULT '',
  raw_output TEXT NOT NULL DEFAULT '',
  started_at TEXT NOT NULL,
  finished_at TEXT
);
CREATE TABLE findings (
  fingerprint TEXT PRIMARY KEY,
  agent TEXT NOT NULL,
  category TEXT NOT NULL,
  title TEXT NOT NULL,
  severity TEXT NOT NULL,
  files TEXT NOT NULL,
  evidence TEXT NOT NULL,
  recommendation TEXT NOT NULL,
  status TEXT NOT NULL,
  issue_number INTEGER NOT NULL DEFAULT 0,
  verdict_source TEXT NOT NULL DEFAULT '',
  retro_pending INTEGER NOT NULL DEFAULT 0,
  first_run_id INTEGER NOT NULL,
  last_run_id INTEGER NOT NULL,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE TABLE skill_revisions (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  agent TEXT NOT NULL,
  revision INTEGER NOT NULL,
  content TEXT NOT NULL,
  diff TEXT NOT NULL DEFAULT '',
  trigger TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT NOT NULL);
```

- [ ] **Step 2: Write failing tests**

```go
package store

import (
	"path/filepath"
	"testing"
)

func TestOpenMigrateIdempotent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.sqlite")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(p) // second open re-runs migration check
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec(`INSERT INTO kv (k, v) VALUES ('x', 'y')`); err != nil {
		t.Fatal(err)
	}
}

func TestKV(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "a.sqlite"))
	defer s.Close()
	if v, _ := s.KVGet("absent"); v != "" {
		t.Fatalf("absent = %q", v)
	}
	if err := s.KVSet("wm", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := s.KVSet("wm", "2026-02-01T00:00:00Z"); err != nil {
		t.Fatal(err) // upsert
	}
	if v, _ := s.KVGet("wm"); v != "2026-02-01T00:00:00Z" {
		t.Fatalf("wm = %q", v)
	}
}
```

- [ ] **Step 3: Run to verify failure**

Run: `go test ./internal/store/` — Expected: FAIL (undefined: Open)

- [ ] **Step 4: Implement store.go**

```go
package store

import (
	"database/sql"
	"embed"
	"fmt"
	"sort"
	"strconv"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Store struct {
	DB *sql.DB
}

func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, err
	}
	s := &Store{DB: db}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

func (s *Store) migrate() error {
	if _, err := s.DB.Exec(`CREATE TABLE IF NOT EXISTS kv (k TEXT PRIMARY KEY, v TEXT NOT NULL)`); err != nil {
		return err
	}
	cur := 0
	if v, err := s.KVGet("schema_version"); err != nil {
		return err
	} else if v != "" {
		cur, _ = strconv.Atoi(v)
	}
	entries, err := migrations.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for i, name := range names {
		version := i + 1
		if version <= cur {
			continue
		}
		sqlBytes, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		tx, err := s.DB.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(sqlBytes)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", name, err)
		}
		if _, err := tx.Exec(`INSERT INTO kv (k, v) VALUES ('schema_version', ?)
			ON CONFLICT(k) DO UPDATE SET v = excluded.v`, strconv.Itoa(version)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) KVGet(k string) (string, error) {
	var v string
	err := s.DB.QueryRow(`SELECT v FROM kv WHERE k = ?`, k).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

func (s *Store) KVSet(k, v string) error {
	_, err := s.DB.Exec(`INSERT INTO kv (k, v) VALUES (?, ?)
		ON CONFLICT(k) DO UPDATE SET v = excluded.v`, k, v)
	return err
}
```

Note: `0001_init.sql` also creates `kv`; the bootstrap `CREATE TABLE IF NOT EXISTS` makes that harmless — change the migration's kv line to `CREATE TABLE IF NOT EXISTS kv (...)` so both paths agree.

- [ ] **Step 5: Run tests, commit**

Run: `go test ./internal/store/` — Expected: PASS

```bash
git add internal/store
git commit -m "feat: sqlite store with embedded migrations and kv"
```

---

### Task 4: Marker extraction and findings report schema

**Files:**
- Create: `internal/runner/extract.go`, `internal/runner/extract_test.go`, `internal/scan/report.go`, `internal/scan/report_test.go`

**Interfaces:**
- Produces: `runner.ExtractMarked(raw, begin, end string) (string, error)`; `runner.ExtractJSON(raw string) ([]byte, error)` (uses `BEGIN_AGENTS_JSON`/`END_AGENTS_JSON`); `scan.Finding{Title, Severity, Category string; Files []scan.FileRef; Evidence, Recommendation, FingerprintHint string}`; `scan.FileRef{Path string; Line int}`; `scan.AgentReport{Findings []Finding; Notes string}`; `scan.ParseReport(data []byte) (*AgentReport, error)`.

- [ ] **Step 1: Write failing tests**

`internal/runner/extract_test.go`:

```go
package runner

import (
	"strings"
	"testing"
)

func TestExtractJSON(t *testing.T) {
	raw := "thinking...\nBEGIN_AGENTS_JSON\n{\"a\": 1}\nEND_AGENTS_JSON\ntrailing"
	got, err := ExtractJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != `{"a": 1}` {
		t.Fatalf("got %q", got)
	}
}

func TestExtractJSONTakesLastBlock(t *testing.T) {
	raw := "BEGIN_AGENTS_JSON\n{\"draft\": true}\nEND_AGENTS_JSON\nrevised:\nBEGIN_AGENTS_JSON\n{\"final\": true}\nEND_AGENTS_JSON"
	got, _ := ExtractJSON(raw)
	if !strings.Contains(string(got), "final") {
		t.Fatalf("got %q", got)
	}
}

func TestExtractJSONMissing(t *testing.T) {
	if _, err := ExtractJSON("no markers here"); err == nil {
		t.Fatal("want error")
	}
}
```

`internal/scan/report_test.go`:

```go
package scan

import (
	"strings"
	"testing"
)

const validReport = `{
  "findings": [{
    "title": "SQL concatenation in export",
    "severity": "high",
    "category": "sql-injection",
    "files": [{"path": "server/export.go", "line": 118}],
    "evidence": "fmt.Sprintf builds the query",
    "recommendation": "use parameters",
    "fingerprint_hint": "export handler builds sql"
  }],
  "notes": "checked auth paths, clean"
}`

func TestParseReportValid(t *testing.T) {
	r, err := ParseReport([]byte(validReport))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Findings) != 1 || r.Findings[0].Severity != "high" || r.Notes == "" {
		t.Fatalf("bad parse: %+v", r)
	}
}

func TestParseReportRejects(t *testing.T) {
	bad := []string{
		strings.Replace(validReport, `"high"`, `"catastrophic"`, 1),      // bad severity
		strings.Replace(validReport, `"sql-injection"`, `""`, 1),          // empty category
		strings.Replace(validReport, `"server/export.go"`, `""`, 1),       // empty path
		strings.Replace(validReport, `"SQL concatenation in export"`, `""`, 1), // empty title
	}
	for i, b := range bad {
		if _, err := ParseReport([]byte(b)); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/runner/ ./internal/scan/` — Expected: FAIL (undefined symbols)

- [ ] **Step 3: Implement**

`internal/runner/extract.go`:

```go
package runner

import (
	"fmt"
	"strings"
)

const (
	JSONBegin  = "BEGIN_AGENTS_JSON"
	JSONEnd    = "END_AGENTS_JSON"
	SkillBegin = "BEGIN_AGENTS_SKILL"
	SkillEnd   = "END_AGENTS_SKILL"
)

// ExtractMarked returns the content of the LAST begin/end block, so models
// that draft and then revise are read at their final answer.
func ExtractMarked(raw, begin, end string) (string, error) {
	i := strings.LastIndex(raw, begin)
	if i < 0 {
		return "", fmt.Errorf("marker %s not found in output", begin)
	}
	rest := raw[i+len(begin):]
	j := strings.Index(rest, end)
	if j < 0 {
		return "", fmt.Errorf("marker %s not found after %s", end, begin)
	}
	return strings.TrimSpace(rest[:j]), nil
}

func ExtractJSON(raw string) ([]byte, error) {
	s, err := ExtractMarked(raw, JSONBegin, JSONEnd)
	if err != nil {
		return nil, err
	}
	return []byte(s), nil
}
```

`internal/scan/report.go`:

```go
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
		case len(f.Files) == 0 || f.Files[0].Path == "":
			return nil, fmt.Errorf("finding %d: at least one file with a path required", i)
		case f.FingerprintHint == "":
			return nil, fmt.Errorf("finding %d: empty fingerprint_hint", i)
		}
	}
	return &r, nil
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/runner/ ./internal/scan/` — Expected: PASS

```bash
git add internal/runner internal/scan
git commit -m "feat: output marker extraction and findings report schema"
```

---

### Task 5: Runner interface and adapters (opencode, claude, fake)

**Files:**
- Create: `internal/runner/runner.go`, `internal/runner/opencode.go`, `internal/runner/claude.go`, `internal/runner/fake.go`, `internal/runner/adapters_test.go`

**Interfaces:**
- Produces: `runner.RunRequest{Prompt, Model, WorkDir string; Timeout time.Duration}`; `runner.RunResult{RawOutput, Model string}`; `runner.Runner interface{ Run(ctx context.Context, req RunRequest) (RunResult, error) }`; `runner.NewOpencode(command string) Runner`; `runner.NewClaude(command string) Runner`; `runner.Fake{Queue []string; Err error; Calls []RunRequest}` implementing Runner (pops Queue in order).

- [ ] **Step 1: Write failing tests**

```go
package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeStub creates an executable that prints the given payload and, first,
// its argv (one per line, prefixed ARG:) so tests can assert flag mapping.
func writeStub(t *testing.T, payload string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "stub")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"ARG:$a\"; done\ncat <<'PAYLOAD_EOF'\n" + payload + "\nPAYLOAD_EOF\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOpencodeAdapter(t *testing.T) {
	stub := writeStub(t, "BEGIN_AGENTS_JSON\n{\"findings\":[],\"notes\":\"\"}\nEND_AGENTS_JSON")
	r := NewOpencode(stub)
	res, err := r.Run(context.Background(), RunRequest{
		Prompt: "scan things", Model: "provider/m", WorkDir: t.TempDir(), Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ARG:run", "ARG:--model", "ARG:provider/m", "ARG:scan things", "BEGIN_AGENTS_JSON"} {
		if !strings.Contains(res.RawOutput, want) {
			t.Fatalf("output missing %q:\n%s", want, res.RawOutput)
		}
	}
	if res.Model != "provider/m" {
		t.Fatalf("model = %q", res.Model)
	}
}

func TestClaudeAdapterUnwrapsEnvelope(t *testing.T) {
	stub := writeStub(t, `{"result": "hello BEGIN_AGENTS_JSON {} END_AGENTS_JSON", "is_error": false}`)
	r := NewClaude(stub)
	res, err := r.Run(context.Background(), RunRequest{Prompt: "p", Model: "m", WorkDir: t.TempDir(), Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.RawOutput, "hello BEGIN_AGENTS_JSON") {
		t.Fatalf("envelope not unwrapped: %q", res.RawOutput)
	}
}

func TestTimeoutKillsProcess(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sleeper")
	os.WriteFile(p, []byte("#!/bin/sh\nsleep 30\n"), 0o755)
	r := NewOpencode(p)
	start := time.Now()
	_, err := r.Run(context.Background(), RunRequest{Prompt: "p", Model: "m", WorkDir: dir, Timeout: 200 * time.Millisecond})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout not enforced: err=%v elapsed=%s", err, time.Since(start))
	}
}

func TestFakeRunner(t *testing.T) {
	f := &Fake{Queue: []string{"one", "two"}}
	a, _ := f.Run(context.Background(), RunRequest{Prompt: "p1"})
	b, _ := f.Run(context.Background(), RunRequest{Prompt: "p2"})
	if a.RawOutput != "one" || b.RawOutput != "two" || len(f.Calls) != 2 {
		t.Fatalf("fake misbehaved: %q %q %d", a.RawOutput, b.RawOutput, len(f.Calls))
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/runner/` — Expected: FAIL (undefined: NewOpencode …)

- [ ] **Step 3: Implement**

`internal/runner/runner.go`:

```go
package runner

import (
	"context"
	"time"
)

type RunRequest struct {
	Prompt  string
	Model   string
	WorkDir string
	Timeout time.Duration
}

type RunResult struct {
	RawOutput string
	Model     string
}

type Runner interface {
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}
```

`internal/runner/opencode.go`:

```go
package runner

import (
	"context"
	"fmt"
	"os/exec"
)

type opencodeRunner struct{ command string }

func NewOpencode(command string) Runner { return &opencodeRunner{command} }

func (r *opencodeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "run", "--model", req.Model, req.Prompt)
	cmd.Dir = req.WorkDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return RunResult{}, fmt.Errorf("opencode: %w: %s", err, truncate(string(out), 2000))
	}
	return RunResult{RawOutput: string(out), Model: req.Model}, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
```

`internal/runner/claude.go`:

```go
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
)

type claudeRunner struct{ command string }

func NewClaude(command string) Runner { return &claudeRunner{command} }

func (r *claudeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	ctx, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.command, "-p", "--model", req.Model, "--output-format", "json")
	cmd.Dir = req.WorkDir
	cmd.Stdin = strings.NewReader(req.Prompt)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return RunResult{}, fmt.Errorf("claude: %w: %s", err, truncate(string(out), 2000))
	}
	raw := string(out)
	var envelope struct {
		Result  string `json:"result"`
		IsError bool   `json:"is_error"`
	}
	// The stub/CLI prints argv lines before the JSON in tests; find the JSON object.
	if i := strings.Index(raw, "{"); i >= 0 {
		if json.Unmarshal([]byte(raw[i:]), &envelope) == nil && envelope.Result != "" {
			if envelope.IsError {
				return RunResult{}, fmt.Errorf("claude reported error: %s", truncate(envelope.Result, 2000))
			}
			raw = envelope.Result
		}
	}
	return RunResult{RawOutput: raw, Model: req.Model}, nil
}
```

`internal/runner/fake.go`:

```go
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
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/runner/` — Expected: PASS

```bash
git add internal/runner
git commit -m "feat: opencode, claude, and fake runner adapters"
```

---

### Task 6: Managed git clone, snapshots, diff scope

**Files:**
- Create: `internal/gitrepo/gitrepo.go`, `internal/gitrepo/gitrepo_test.go`

**Interfaces:**
- Produces: `gitrepo.Ensure(ctx context.Context, cloneURL, dir string) (*Repo, error)` (clones if absent, else fetches); `(*Repo).Snapshot(ctx context.Context, baseBranch string) (*Snapshot, error)`; `Snapshot{Dir, SHA string}`; `(*Snapshot).Remove() error`; `(*Repo).ChangedFiles(ctx context.Context, fromSHA, toSHA string) ([]string, error)`.

- [ ] **Step 1: Write failing tests with a fixture origin**

```go
package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// makeOrigin creates a bare-ish origin with two commits on main and returns
// its path plus both commit SHAs.
func makeOrigin(t *testing.T) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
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
	run("init", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644)
	run("add", ".")
	run("commit", "-m", "c1")
	first = firstLine(run("rev-parse", "HEAD"))
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("two"), 0o644)
	run("add", ".")
	run("commit", "-m", "c2")
	second = firstLine(run("rev-parse", "HEAD"))
	return dir, first, second
}

func TestEnsureSnapshotChangedFiles(t *testing.T) {
	origin, first, second := makeOrigin(t)
	ctx := context.Background()
	r, err := Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Snapshot(ctx, "main")
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Remove()
	if snap.SHA != second {
		t.Fatalf("snapshot SHA = %s, want %s", snap.SHA, second)
	}
	if _, err := os.Stat(filepath.Join(snap.Dir, "b.txt")); err != nil {
		t.Fatal("snapshot missing tracked file")
	}
	files, err := r.ChangedFiles(ctx, first, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("changed = %v", files)
	}
	// Ensure again fetches instead of failing on existing clone.
	if _, err := Ensure(ctx, origin, r.Dir()); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRemoveCleans(t *testing.T) {
	origin, _, _ := makeOrigin(t)
	ctx := context.Background()
	r, _ := Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	snap, _ := r.Snapshot(ctx, "main")
	if err := snap.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snap.Dir); !os.IsNotExist(err) {
		t.Fatal("worktree dir still exists")
	}
}
```

Helper `firstLine(s string) string` returns `strings.TrimSpace` of the text before the first newline.

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/gitrepo/` — Expected: FAIL (undefined: Ensure)

- [ ] **Step 3: Implement**

```go
package gitrepo

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

type Repo struct{ dir string }

func (r *Repo) Dir() string { return r.dir }

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func Ensure(ctx context.Context, cloneURL, dir string) (*Repo, error) {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		if _, err := git(ctx, dir, "fetch", "origin", "--prune"); err != nil {
			return nil, err
		}
		return &Repo{dir}, nil
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return nil, err
	}
	if _, err := git(ctx, filepath.Dir(dir), "clone", cloneURL, dir); err != nil {
		return nil, err
	}
	return &Repo{dir}, nil
}

type Snapshot struct {
	Dir  string
	SHA  string
	repo *Repo
}

func (r *Repo) Snapshot(ctx context.Context, baseBranch string) (*Snapshot, error) {
	if _, err := git(ctx, r.dir, "fetch", "origin", "--prune"); err != nil {
		return nil, err
	}
	sha, err := git(ctx, r.dir, "rev-parse", "origin/"+baseBranch)
	if err != nil {
		return nil, err
	}
	wt, err := os.MkdirTemp("", "agents-snapshot-*")
	if err != nil {
		return nil, err
	}
	if _, err := git(ctx, r.dir, "worktree", "add", "--detach", wt, sha); err != nil {
		os.RemoveAll(wt)
		return nil, err
	}
	return &Snapshot{Dir: wt, SHA: sha, repo: r}, nil
}

func (s *Snapshot) Remove() error {
	_, err := git(context.Background(), s.repo.dir, "worktree", "remove", "--force", s.Dir)
	if err != nil {
		os.RemoveAll(s.Dir) // best effort; prune metadata later
	}
	_, _ = git(context.Background(), s.repo.dir, "worktree", "prune")
	if _, statErr := os.Stat(s.Dir); statErr == nil {
		return fmt.Errorf("worktree %s not removed", s.Dir)
	}
	return nil
}

func (r *Repo) ChangedFiles(ctx context.Context, fromSHA, toSHA string) ([]string, error) {
	out, err := git(ctx, r.dir, "diff", "--name-only", fromSHA+".."+toSHA)
	if err != nil {
		return nil, err
	}
	if out == "" {
		return nil, nil
	}
	return strings.Split(out, "\n"), nil
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/gitrepo/` — Expected: PASS

```bash
git add internal/gitrepo
git commit -m "feat: managed clone, detached snapshots, diff scope"
```

---

### Task 7: Store domain methods (runs, agent runs, findings, skills)

**Files:**
- Create: `internal/store/runs.go`, `internal/store/findings.go`, `internal/store/skills.go`, `internal/store/domain_test.go`

**Interfaces:**
- Produces (all on `*Store`):
  - `CreateRun(group, scope string) (int64, error)` (state `pending`), `SetRunState(id int64, state string) error`, `SetRunCommit(id int64, sha string) error`, `FinishRun(id int64, state, errMsg string) error`, `LastSuccessfulCommit(group string) (string, error)` (empty when none: any run with state `done` or `partial`), `MarkInterrupted() (int64, error)` (active states → `failed`, error `interrupted`), `PruneFinishedRuns(days int) (int64, error)`.
  - `CreateAgentRun(runID int64, agent, model string) (int64, error)`, `FinishAgentRun(id int64, state string, findingsCount int, notes, errMsg, rawOutput string) error` (rawOutput truncated to 64 KiB).
  - `Finding{Fingerprint, Agent, Category, Title, Severity, FilesJSON, Evidence, Recommendation, Status, VerdictSource string; IssueNumber int; RetroPending bool; FirstRunID, LastRunID int64}`.
  - `GetFinding(fp string) (*Finding, error)` (nil, nil when absent), `InsertFinding(f *Finding, runID int64) error` (status `pending_file`), `TouchFinding(fp string, runID int64) error`, `SetFindingStatus(fp, status, source string) error` (also sets `retro_pending=1` when status is `false_positive`), `SetFindingIssue(fp string, issue int) error` (status → `filed`), `ListFindingsByStatus(status string) ([]Finding, error)`, `FindingByIssue(issue int) (*Finding, error)`, `ListRetroPending(agent string) ([]Finding, error)`, `ClearRetroPending(agent string) error`.
  - `AddSkillRevision(agent, content, diff, trigger string) (int, error)` (auto-increments revision per agent), `LatestSkillRevision(agent string) (revision int, content string, err error)` (0, "" when none).

- [ ] **Step 1: Write failing tests**

`internal/store/domain_test.go` (representative core; write all of these):

```go
package store

import (
	"path/filepath"
	"testing"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRunLifecycle(t *testing.T) {
	s := openTest(t)
	id, err := s.CreateRun("regular", "diff")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRunCommit(id, "abc123"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishRun(id, "done", ""); err != nil {
		t.Fatal(err)
	}
	sha, err := s.LastSuccessfulCommit("regular")
	if err != nil || sha != "abc123" {
		t.Fatalf("sha=%q err=%v", sha, err)
	}
	if sha, _ := s.LastSuccessfulCommit("weekly"); sha != "" {
		t.Fatalf("wrong group leaked: %q", sha)
	}
}

func TestMarkInterrupted(t *testing.T) {
	s := openTest(t)
	id, _ := s.CreateRun("regular", "diff")
	s.SetRunState(id, "scanning")
	n, err := s.MarkInterrupted()
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if sha, _ := s.LastSuccessfulCommit("regular"); sha != "" {
		t.Fatal("interrupted run counted as successful")
	}
}

func TestFindingLifecycle(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	f := &Finding{Fingerprint: "fp1", Agent: "security", Category: "sqli",
		Title: "t", Severity: "high", FilesJSON: `[{"path":"a.go"}]`,
		Evidence: "e", Recommendation: "r"}
	if err := s.InsertFinding(f, run); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetFinding("fp1")
	if err != nil || got == nil || got.Status != "pending_file" {
		t.Fatalf("got=%+v err=%v", got, err)
	}
	if err := s.SetFindingIssue("fp1", 42); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetFinding("fp1")
	if got.Status != "filed" || got.IssueNumber != 42 {
		t.Fatalf("after filing: %+v", got)
	}
	byIssue, _ := s.FindingByIssue(42)
	if byIssue == nil || byIssue.Fingerprint != "fp1" {
		t.Fatal("FindingByIssue failed")
	}
	if err := s.SetFindingStatus("fp1", "false_positive", "github"); err != nil {
		t.Fatal(err)
	}
	pend, _ := s.ListRetroPending("security")
	if len(pend) != 1 {
		t.Fatalf("retro pending = %d", len(pend))
	}
	s.ClearRetroPending("security")
	if pend, _ := s.ListRetroPending("security"); len(pend) != 0 {
		t.Fatal("retro pending not cleared")
	}
	if missing, err := s.GetFinding("nope"); err != nil || missing != nil {
		t.Fatalf("absent finding: %v %v", missing, err)
	}
}

func TestSkillRevisions(t *testing.T) {
	s := openTest(t)
	if rev, content, err := s.LatestSkillRevision("security"); err != nil || rev != 0 || content != "" {
		t.Fatalf("empty: %d %q %v", rev, content, err)
	}
	r1, _ := s.AddSkillRevision("security", "v1", "", "retrospective")
	r2, _ := s.AddSkillRevision("security", "v2", "diff", "retrospective")
	if r1 != 1 || r2 != 2 {
		t.Fatalf("revisions: %d %d", r1, r2)
	}
	rev, content, _ := s.LatestSkillRevision("security")
	if rev != 2 || content != "v2" {
		t.Fatalf("latest: %d %q", rev, content)
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/store/` — Expected: FAIL (undefined methods)

- [ ] **Step 3: Implement the three files**

`internal/store/runs.go` — timestamps via `time.Now().UTC().Format(time.RFC3339)` in a package-level `func now() string`:

```go
package store

import "time"

func now() string { return time.Now().UTC().Format(time.RFC3339) }

func (s *Store) CreateRun(group, scope string) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO runs (grp, scope, state, started_at) VALUES (?, ?, 'pending', ?)`,
		group, scope, now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) SetRunState(id int64, state string) error {
	_, err := s.DB.Exec(`UPDATE runs SET state = ? WHERE id = ?`, state, id)
	return err
}

func (s *Store) SetRunCommit(id int64, sha string) error {
	_, err := s.DB.Exec(`UPDATE runs SET commit_sha = ? WHERE id = ?`, sha, id)
	return err
}

func (s *Store) FinishRun(id int64, state, errMsg string) error {
	_, err := s.DB.Exec(`UPDATE runs SET state = ?, error = ?, finished_at = ? WHERE id = ?`,
		state, errMsg, now(), id)
	return err
}

func (s *Store) LastSuccessfulCommit(group string) (string, error) {
	var sha string
	err := s.DB.QueryRow(`SELECT commit_sha FROM runs
		WHERE grp = ? AND state IN ('done','partial') AND commit_sha != ''
		ORDER BY id DESC LIMIT 1`, group).Scan(&sha)
	if err != nil {
		if err.Error() == "sql: no rows in result set" {
			return "", nil
		}
		return "", err
	}
	return sha, nil
}
```

(Use `errors.Is(err, sql.ErrNoRows)`, not the string compare above — the string form is shown only to keep the snippet short; write the `errors.Is` form.) Implement `MarkInterrupted` (`UPDATE runs SET state='failed', error='interrupted', finished_at=? WHERE state NOT IN ('done','partial','failed')` returning `RowsAffected`), `PruneFinishedRuns(days)` (`DELETE FROM agent_runs WHERE run_id IN (SELECT id FROM runs WHERE state IN ('done','partial','failed') AND finished_at < ?)` then the same for `runs`, cutoff `time.Now().UTC().AddDate(0,0,-days)`), `CreateAgentRun`, `FinishAgentRun` (truncate rawOutput to 65536 bytes) in the same style.

`internal/store/findings.go` — `Finding` struct exactly as in Interfaces; `scanFinding(row interface{ Scan(...any) error }) (*Finding, error)` helper shared by `GetFinding`/`FindingByIssue`/list queries; `InsertFinding` sets `status='pending_file'`, `first_run_id=last_run_id=runID`, `created_at=updated_at=now()`; `SetFindingStatus` sets `retro_pending=1` when the new status is `false_positive`; every UPDATE also sets `updated_at`.

`internal/store/skills.go` — `AddSkillRevision` computes `COALESCE(MAX(revision),0)+1` for the agent inside a transaction; `LatestSkillRevision` maps `sql.ErrNoRows` to `(0, "", nil)`.

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/store/` — Expected: PASS

```bash
git add internal/store
git commit -m "feat: run, finding, and skill revision persistence"
```

---

### Task 8: GitHub REST client

**Files:**
- Create: `internal/github/client.go`, `internal/github/client_test.go`

**Interfaces:**
- Produces: `github.New(repo, token string, opts ...Option) *Client`; `github.WithBaseURL(u string) Option`; `(*Client).EnsureLabels(ctx context.Context, labels []string) error`; `(*Client).CreateIssue(ctx context.Context, title, body string, labels []string) (int, error)`; `(*Client).ListUpdatedIssues(ctx context.Context, label string, since time.Time) ([]Issue, error)`; `(*Client).Reopen(ctx context.Context, number int) error`; `github.Issue{Number int; State, StateReason, Body string; Labels []string; UpdatedAt time.Time}`.

- [ ] **Step 1: Write failing tests against httptest**

```go
package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fakeGitHub records requests and serves canned responses.
type fakeGitHub struct {
	mux      *http.ServeMux
	created  []map[string]any
	patched  map[int]map[string]any
	labels   []string
	issues   []map[string]any // served by list endpoint
}

func newFake(t *testing.T) (*fakeGitHub, *Client) {
	t.Helper()
	f := &fakeGitHub{mux: http.NewServeMux(), patched: map[int]map[string]any{}, labels: []string{"agent-scan"}}
	f.mux.HandleFunc("GET /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		out := []map[string]string{}
		for _, l := range f.labels {
			out = append(out, map[string]string{"name": l})
		}
		json.NewEncoder(w).Encode(out)
	})
	f.mux.HandleFunc("POST /repos/acme/webapp/labels", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]string
		json.NewDecoder(r.Body).Decode(&b)
		f.labels = append(f.labels, b["name"])
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(b)
	})
	f.mux.HandleFunc("POST /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(401)
			return
		}
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		f.created = append(f.created, b)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(map[string]any{"number": 100 + len(f.created)})
	})
	f.mux.HandleFunc("GET /repos/acme/webapp/issues", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(f.issues)
	})
	f.mux.HandleFunc("PATCH /repos/acme/webapp/issues/", func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		var n int
		if _, err := fmtSscanfPath(r.URL.Path, &n); err != nil {
			w.WriteHeader(400)
			return
		}
		f.patched[n] = b
		json.NewEncoder(w).Encode(map[string]any{"number": n})
	})
	srv := httptest.NewServer(f.mux)
	t.Cleanup(srv.Close)
	return f, New("acme/webapp", "tok", WithBaseURL(srv.URL))
}

func TestCreateIssueAndEnsureLabels(t *testing.T) {
	f, c := newFake(t)
	if err := c.EnsureLabels(context.Background(), []string{"agent-scan", "agent:security"}); err != nil {
		t.Fatal(err)
	}
	if len(f.labels) != 2 {
		t.Fatalf("labels = %v", f.labels) // only the missing one created
	}
	n, err := c.CreateIssue(context.Background(), "Title", "Body", []string{"agent-scan"})
	if err != nil || n != 101 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if f.created[0]["title"] != "Title" {
		t.Fatalf("payload = %v", f.created[0])
	}
}

func TestListUpdatedIssues(t *testing.T) {
	f, c := newFake(t)
	f.issues = []map[string]any{{
		"number": 7, "state": "closed", "state_reason": "not_planned",
		"body": "x <!-- agents-fingerprint: abc -->",
		"labels": []map[string]string{{"name": "agent-scan"}},
		"updated_at": "2026-08-15T10:00:00Z",
	}}
	got, err := c.ListUpdatedIssues(context.Background(), "agent-scan", time.Time{})
	if err != nil || len(got) != 1 {
		t.Fatalf("got=%v err=%v", got, err)
	}
	i := got[0]
	if i.Number != 7 || i.StateReason != "not_planned" || i.Labels[0] != "agent-scan" {
		t.Fatalf("issue = %+v", i)
	}
}

func TestReopen(t *testing.T) {
	f, c := newFake(t)
	if err := c.Reopen(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	if f.patched[7]["state"] != "open" {
		t.Fatalf("patched = %v", f.patched)
	}
}
```

Helper `fmtSscanfPath(path string, n *int) (int, error)` wraps `fmt.Sscanf(path, "/repos/acme/webapp/issues/%d", n)`.

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/github/` — Expected: FAIL (undefined: New)

- [ ] **Step 3: Implement client.go**

```go
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type Client struct {
	base  string
	repo  string
	token string
	hc    *http.Client
}

type Option func(*Client)

func WithBaseURL(u string) Option { return func(c *Client) { c.base = u } }

func New(repo, token string, opts ...Option) *Client {
	c := &Client{base: "https://api.github.com", repo: repo, token: token,
		hc: &http.Client{Timeout: 30 * time.Second}}
	for _, o := range opts {
		o(c)
	}
	return c
}

func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("github %s %s: %d: %s", method, path, resp.StatusCode, msg)
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type Issue struct {
	Number      int
	State       string
	StateReason string
	Body        string
	Labels      []string
	UpdatedAt   time.Time
}

type wireIssue struct {
	Number      int       `json:"number"`
	State       string    `json:"state"`
	StateReason string    `json:"state_reason"`
	Body        string    `json:"body"`
	UpdatedAt   time.Time `json:"updated_at"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

func (c *Client) EnsureLabels(ctx context.Context, labels []string) error {
	var existing []struct {
		Name string `json:"name"`
	}
	if err := c.do(ctx, "GET", "/repos/"+c.repo+"/labels?per_page=100", nil, &existing); err != nil {
		return err
	}
	have := map[string]bool{}
	for _, l := range existing {
		have[l.Name] = true
	}
	for _, l := range labels {
		if have[l] {
			continue
		}
		if err := c.do(ctx, "POST", "/repos/"+c.repo+"/labels",
			map[string]string{"name": l, "color": "ededed"}, nil); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	var out struct {
		Number int `json:"number"`
	}
	err := c.do(ctx, "POST", "/repos/"+c.repo+"/issues",
		map[string]any{"title": title, "body": body, "labels": labels}, &out)
	return out.Number, err
}

func (c *Client) ListUpdatedIssues(ctx context.Context, label string, since time.Time) ([]Issue, error) {
	q := url.Values{"labels": {label}, "state": {"all"}, "per_page": {"100"}, "sort": {"updated"}, "direction": {"asc"}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	var wire []wireIssue
	if err := c.do(ctx, "GET", "/repos/"+c.repo+"/issues?"+q.Encode(), nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Issue, 0, len(wire))
	for _, w := range wire {
		i := Issue{Number: w.Number, State: w.State, StateReason: w.StateReason,
			Body: w.Body, UpdatedAt: w.UpdatedAt}
		for _, l := range w.Labels {
			i.Labels = append(i.Labels, l.Name)
		}
		out = append(out, i)
	}
	return out, nil
}

func (c *Client) Reopen(ctx context.Context, number int) error {
	return c.do(ctx, "PATCH", fmt.Sprintf("/repos/%s/issues/%d", c.repo, number),
		map[string]string{"state": "open"}, nil)
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/github/` — Expected: PASS

```bash
git add internal/github
git commit -m "feat: thin github rest client"
```

---

### Task 9: Prompt assembly

**Files:**
- Create: `internal/scan/prompt.go`, `internal/scan/prompt_test.go`

**Interfaces:**
- Produces: `scan.PromptInput{Profile, Skill string; Scope string /* "diff"|"full" */; ScopeFiles []string; MaxFindings int}`; `scan.BuildScanPrompt(in PromptInput) string`.

- [ ] **Step 1: Write failing tests**

```go
package scan

import (
	"strings"
	"testing"
)

func TestBuildScanPrompt(t *testing.T) {
	p := BuildScanPrompt(PromptInput{
		Profile:    "You are a security reviewer.",
		Skill:      "Skip vendored code under third_party/.",
		Scope:      "diff",
		ScopeFiles: []string{"server/export.go", "server/auth.go"},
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
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestBuildScanPrompt` — Expected: FAIL (undefined: BuildScanPrompt)

- [ ] **Step 3: Implement prompt.go**

```go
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
	if in.Scope == "diff" && len(in.ScopeFiles) > 0 {
		b.WriteString("Focus on these recently changed files (you may read any file for context, but findings must be grounded in this list):\n")
		for _, f := range in.ScopeFiles {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	} else {
		b.WriteString("Review the entire repository.\n")
	}
	b.WriteString("\nThe checkout is read-only: do not modify, create, or delete any file.\n\n")
	fmt.Fprintf(&b, reportContract, in.MaxFindings)
	return b.String()
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/scan/` — Expected: PASS

```bash
git add internal/scan
git commit -m "feat: scan prompt assembly"
```

---

### Task 10: Dedup (exact, regression, near-duplicate triage)

**Files:**
- Create: `internal/scan/dedup.go`, `internal/scan/dedup_test.go`

**Interfaces:**
- Consumes: `store.Store` methods and `runner.Fake` from earlier tasks; `fingerprint.Compute`.
- Produces: `scan.Decision{Finding Finding; Fingerprint string; Action string /* "file" | "skip" | "regression" */; IssueNumber int /* set for regression */}`; `scan.Dedup(ctx context.Context, st *store.Store, triage runner.Runner, triageModel string, runID int64, agent string, findings []Finding) ([]Decision, error)`.

- [ ] **Step 1: Write failing tests**

```go
package scan

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "t.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func mkFinding(title, hint string) Finding {
	return Finding{Title: title, Severity: "high", Category: "sqli",
		Files: []FileRef{{Path: "a.go"}}, Evidence: "e", Recommendation: "r",
		FingerprintHint: hint}
}

// triage fake that answers "everything is new"
func allNewTriage(n int) *runner.Fake {
	decisions := make([]map[string]any, n)
	for i := range decisions {
		decisions[i] = map[string]any{"index": i, "new": true}
	}
	b, _ := json.Marshal(map[string]any{"decisions": decisions})
	return &runner.Fake{Queue: []string{"BEGIN_AGENTS_JSON\n" + string(b) + "\nEND_AGENTS_JSON"}}
}

func TestDedupExactSkip(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "same hint")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(fp, 9)

	dec, err := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec) != 1 || dec[0].Action != "skip" {
		t.Fatalf("decisions = %+v", dec)
	}
}

func TestDedupFalsePositiveHardBlock(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "fp hint")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingStatus(fp, "false_positive", "github")

	dec, _ := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if dec[0].Action != "skip" {
		t.Fatalf("false positive re-surfaced: %+v", dec[0])
	}
}

func TestDedupRegression(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "fixed hint")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(fp, 15)
	s.SetFindingStatus(fp, "fixed", "github")

	dec, _ := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if dec[0].Action != "regression" || dec[0].IssueNumber != 15 {
		t.Fatalf("regression not detected: %+v", dec[0])
	}
}

func TestDedupNearDuplicateViaTriage(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	// an open filed finding the triage model will call a duplicate
	old := mkFinding("old title", "old hint")
	oldFP := fingerprint.Compute("security", old.Category, old.Files[0].Path, old.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: oldFP, Agent: "security", Category: old.Category,
		Title: old.Title, Severity: old.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(oldFP, 30)

	fresh := mkFinding("rephrased title", "different hint")
	dup, _ := json.Marshal(map[string]any{"decisions": []map[string]any{
		{"index": 0, "duplicate_of_issue": 30}}})
	triage := &runner.Fake{Queue: []string{"BEGIN_AGENTS_JSON\n" + string(dup) + "\nEND_AGENTS_JSON"}}

	dec, err := Dedup(context.Background(), s, triage, "m", run, "security", []Finding{fresh})
	if err != nil {
		t.Fatal(err)
	}
	if dec[0].Action != "skip" {
		t.Fatalf("near-dup not skipped: %+v", dec[0])
	}
	// duplicate recorded in store
	got, _ := s.GetFinding(dec[0].Fingerprint)
	if got == nil || got.Status != "duplicate" {
		t.Fatalf("duplicate not persisted: %+v", got)
	}
}

func TestDedupTriageFailureFilesAnyway(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	triage := &runner.Fake{Queue: []string{"no markers, model rambled"}}
	dec, err := Dedup(context.Background(), s, triage, "m", run, "security",
		[]Finding{mkFinding("t", "h")})
	if err != nil {
		t.Fatal(err)
	}
	if dec[0].Action != "file" {
		t.Fatalf("triage failure must fail open (file), got %+v", dec[0])
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestDedup` — Expected: FAIL (undefined: Dedup)

- [ ] **Step 3: Implement dedup.go**

```go
package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/satoru-falkon/agents/internal/fingerprint"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type Decision struct {
	Finding     Finding
	Fingerprint string
	Action      string // "file" | "skip" | "regression"
	IssueNumber int
}

func Dedup(ctx context.Context, st *store.Store, triage runner.Runner, triageModel string,
	runID int64, agent string, findings []Finding) ([]Decision, error) {

	decisions := make([]Decision, 0, len(findings))
	var candidates []int // indexes into decisions that survive exact matching

	for _, f := range findings {
		fp := fingerprint.Compute(agent, f.Category, f.Files[0].Path, f.FingerprintHint)
		d := Decision{Finding: f, Fingerprint: fp}
		existing, err := st.GetFinding(fp)
		if err != nil {
			return nil, err
		}
		switch {
		case existing == nil:
			d.Action = "file"
			candidates = append(candidates, len(decisions))
		case existing.Status == "fixed":
			d.Action = "regression"
			d.IssueNumber = existing.IssueNumber
			st.TouchFinding(fp, runID)
		default: // filed, false_positive, duplicate, suppressed, pending_file
			d.Action = "skip"
			st.TouchFinding(fp, runID)
		}
		decisions = append(decisions, d)
	}

	if len(candidates) == 0 {
		return decisions, nil
	}
	open, err := st.ListFindingsByStatus("filed")
	if err != nil {
		return nil, err
	}
	if len(open) == 0 {
		return decisions, nil
	}

	dupOf, err := nearDuplicates(ctx, triage, triageModel, decisions, candidates, open)
	if err != nil {
		// Fail open: better a duplicate issue than a silently dropped finding.
		return decisions, nil
	}
	for idx, issue := range dupOf {
		d := &decisions[idx]
		d.Action = "skip"
		st.InsertFinding(&store.Finding{Fingerprint: d.Fingerprint, Agent: agent,
			Category: d.Finding.Category, Title: d.Finding.Title, Severity: d.Finding.Severity,
			FilesJSON: mustJSON(d.Finding.Files), Evidence: d.Finding.Evidence,
			Recommendation: d.Finding.Recommendation}, runID)
		st.SetFindingStatus(d.Fingerprint, "duplicate", "triage")
		_ = issue
	}
	return decisions, nil
}

func nearDuplicates(ctx context.Context, triage runner.Runner, model string,
	decisions []Decision, candidates []int, open []store.Finding) (map[int]int, error) {

	var b strings.Builder
	b.WriteString("You deduplicate code-scan findings. Existing open issues:\n")
	for _, o := range open {
		fmt.Fprintf(&b, "- issue %d [%s/%s]: %s\n", o.IssueNumber, o.Agent, o.Category, o.Title)
	}
	b.WriteString("\nNew candidate findings:\n")
	for i, idx := range candidates {
		d := decisions[idx]
		fmt.Fprintf(&b, "- index %d [%s]: %s — %s\n", i, d.Finding.Category, d.Finding.Title, d.Finding.FingerprintHint)
	}
	b.WriteString(`
For each candidate decide if it describes the same underlying problem as an existing issue.
Answer between BEGIN_AGENTS_JSON and END_AGENTS_JSON as:
{"decisions": [{"index": 0, "duplicate_of_issue": 123} or {"index": 1, "new": true}, ...]}
`)
	res, err := triage.Run(ctx, runner.RunRequest{Prompt: b.String(), Model: model, Timeout: 5 * time.Minute})
	if err != nil {
		return nil, err
	}
	raw, err := runner.ExtractJSON(res.RawOutput)
	if err != nil {
		return nil, err
	}
	var out struct {
		Decisions []struct {
			Index            int  `json:"index"`
			DuplicateOfIssue int  `json:"duplicate_of_issue"`
			New              bool `json:"new"`
		} `json:"decisions"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	dup := map[int]int{}
	for _, d := range out.Decisions {
		if d.DuplicateOfIssue > 0 && d.Index >= 0 && d.Index < len(candidates) {
			dup[candidates[d.Index]] = d.DuplicateOfIssue
		}
	}
	return dup, nil
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/scan/` — Expected: PASS

```bash
git add internal/scan
git commit -m "feat: exact, regression, and triage-model deduplication"
```

---

### Task 11: Issue filing

**Files:**
- Create: `internal/scan/filing.go`, `internal/scan/filing_test.go`

**Interfaces:**
- Consumes: `github.Client`, `store.Store`, `scan.Decision`.
- Produces: `scan.IssueBody(f Finding, fp, agent, runnerName, model string, runID int64) string`; `scan.FileDecisions(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string, agent, runnerName, model string, runID int64, decisions []Decision) error`. Behavior: `file` → InsertFinding + EnsureLabels(base + `agent:<name>` + `severity:<sev>`) + CreateIssue + SetFindingIssue; `regression` → Reopen(issue) and status back to `filed` (on reopen error, CreateIssue with a "Regression of #N" prefix); `skip` → nothing. Also retries any stored finding with status `pending_file` for this agent (filed before dedup inserted them but issue creation failed previously).

- [ ] **Step 1: Write failing tests**

Reuse the `fakeGitHub` pattern from Task 8 by exporting a constructor for tests: add `internal/github/fake_test.go`? No — cross-package test doubles get messy. Instead `filing_test.go` builds its own minimal `httptest` server (labels GET/POST, issues POST, issues PATCH) exactly like Task 8's, ~40 lines, plus:

```go
func TestFileDecisionsFilesAndRecords(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("SQL concat", "export builds sql")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	gh, created := newFilingFake(t) // returns *github.Client and *[]map[string]any

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "provider/m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "file"}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got == nil || got.Status != "filed" || got.IssueNumber == 0 {
		t.Fatalf("finding after filing: %+v", got)
	}
	body := (*created)[0]["body"].(string)
	for _, want := range []string{"agents-fingerprint: " + fp, "Evidence", "opencode", "provider/m"} {
		if !strings.Contains(body, want) {
			t.Errorf("issue body missing %q", want)
		}
	}
	labels := (*created)[0]["labels"].([]any)
	if len(labels) != 3 { // agent-scan, agent:security, severity:high
		t.Fatalf("labels = %v", labels)
	}
}

func TestFileDecisionsRegressionReopens(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	f := mkFinding("t", "h")
	fp := fingerprint.Compute("security", f.Category, f.Files[0].Path, f.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: f.Category,
		Title: f.Title, Severity: f.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(fp, 15)
	s.SetFindingStatus(fp, "fixed", "github")
	gh, _ := newFilingFake(t)

	err := FileDecisions(context.Background(), gh, s, []string{"agent-scan"},
		"security", "opencode", "m", run,
		[]Decision{{Finding: f, Fingerprint: fp, Action: "regression", IssueNumber: 15}})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := s.GetFinding(fp)
	if got.Status != "filed" {
		t.Fatalf("regression status = %s", got.Status)
	}
}
```

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestFileDecisions` — Expected: FAIL (undefined: FileDecisions)

- [ ] **Step 3: Implement filing.go**

```go
package scan

import (
	"context"
	"fmt"
	"strings"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

func IssueBody(f Finding, fp, agent, runnerName, model string, runID int64) string {
	var b strings.Builder
	b.WriteString("### Evidence\n\n" + f.Evidence + "\n\n### Files\n\n")
	for _, fr := range f.Files {
		if fr.Line > 0 {
			fmt.Fprintf(&b, "- `%s` (line %d)\n", fr.Path, fr.Line)
		} else {
			fmt.Fprintf(&b, "- `%s`\n", fr.Path)
		}
	}
	b.WriteString("\n### Recommendation\n\n" + f.Recommendation + "\n\n---\n")
	fmt.Fprintf(&b, "Reported by agent `%s` (%s, model `%s`) in run #%d.\n", agent, runnerName, model, runID)
	fmt.Fprintf(&b, "Closing as *not planned* (or labeling `false-positive`) teaches the agent not to report this again.\n\n")
	fmt.Fprintf(&b, "<!-- agents-fingerprint: %s -->\n", fp)
	return b.String()
}

func FileDecisions(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string,
	agent, runnerName, model string, runID int64, decisions []Decision) error {

	var firstErr error
	record := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	for _, d := range decisions {
		switch d.Action {
		case "file":
			record(st.InsertFinding(&store.Finding{Fingerprint: d.Fingerprint, Agent: agent,
				Category: d.Finding.Category, Title: d.Finding.Title, Severity: d.Finding.Severity,
				FilesJSON: mustJSON(d.Finding.Files), Evidence: d.Finding.Evidence,
				Recommendation: d.Finding.Recommendation}, runID))
			labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+d.Finding.Severity)
			if err := gh.EnsureLabels(ctx, labels); err != nil {
				record(err)
				continue // finding stays pending_file; retried next run
			}
			n, err := gh.CreateIssue(ctx, d.Finding.Title,
				IssueBody(d.Finding, d.Fingerprint, agent, runnerName, model, runID), labels)
			if err != nil {
				record(err)
				continue
			}
			record(st.SetFindingIssue(d.Fingerprint, n))
		case "regression":
			if err := gh.Reopen(ctx, d.IssueNumber); err != nil {
				labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+d.Finding.Severity)
				n, cErr := gh.CreateIssue(ctx, "Regression of #"+fmt.Sprint(d.IssueNumber)+": "+d.Finding.Title,
					IssueBody(d.Finding, d.Fingerprint, agent, runnerName, model, runID), labels)
				if cErr != nil {
					record(cErr)
					continue
				}
				record(st.SetFindingIssue(d.Fingerprint, n))
			} else {
				record(st.SetFindingStatus(d.Fingerprint, "filed", "engine"))
			}
		}
	}
	// Retry findings stuck in pending_file from earlier failed filings.
	pending, err := st.ListFindingsByStatus("pending_file")
	record(err)
	for _, p := range pending {
		if p.Agent != agent || p.IssueNumber != 0 {
			continue
		}
		var alreadyHandled bool
		for _, d := range decisions {
			if d.Fingerprint == p.Fingerprint {
				alreadyHandled = true
			}
		}
		if alreadyHandled {
			continue
		}
		labels := append(append([]string{}, baseLabels...), "agent:"+agent, "severity:"+p.Severity)
		if err := gh.EnsureLabels(ctx, labels); err != nil {
			record(err)
			continue
		}
		n, err := gh.CreateIssue(ctx, p.Title,
			"### Evidence\n\n"+p.Evidence+"\n\n### Recommendation\n\n"+p.Recommendation+
				"\n\n---\n<!-- agents-fingerprint: "+p.Fingerprint+" -->\n", labels)
		if err != nil {
			record(err)
			continue
		}
		record(st.SetFindingIssue(p.Fingerprint, n))
	}
	return firstErr
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/scan/` — Expected: PASS

```bash
git add internal/scan
git commit -m "feat: github issue filing with regression reopen and pending retry"
```

---

### Task 12: Verdict sync poller

**Files:**
- Create: `internal/scan/sync.go`, `internal/scan/sync_test.go`

**Interfaces:**
- Produces: `scan.SyncVerdicts(ctx context.Context, gh *github.Client, st *store.Store, label string) error`. Behavior: reads watermark from kv key `github_sync_watermark` (RFC3339, zero when absent); lists issues updated since; for each issue, resolves the finding by `FindingByIssue`, falling back to the `<!-- agents-fingerprint: … -->` regex on the body; applies verdicts — closed+`not_planned` or label `false-positive` → `false_positive`; closed+`completed` → `fixed`; open (reopened) while stored status is `fixed`/`false_positive` → `filed`; writes the max processed `UpdatedAt` back to the watermark only when every issue processed without error.

- [ ] **Step 1: Write failing tests**

```go
package scan

import (
	"context"
	"testing"
	// plus the httptest fake from Task 11's newFilingFake, extended with a
	// settable issues list for GET /repos/acme/webapp/issues
)

func TestSyncVerdicts(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	for i, fp := range []string{"fpA", "fpB", "fpC"} {
		s.InsertFinding(&store.Finding{Fingerprint: fp, Agent: "security", Category: "c",
			Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
		s.SetFindingIssue(fp, 10+i)
	}
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{
		issueJSON(10, "closed", "not_planned", "", "2026-08-15T09:00:00Z"),
		issueJSON(11, "closed", "completed", "", "2026-08-15T10:00:00Z"),
		issueJSON(12, "open", "", "false-positive", "2026-08-15T11:00:00Z"), // label verdict
	}
	if err := SyncVerdicts(context.Background(), gh, s, "agent-scan"); err != nil {
		t.Fatal(err)
	}
	assertStatus(t, s, "fpA", "false_positive")
	assertStatus(t, s, "fpB", "fixed")
	assertStatus(t, s, "fpC", "false_positive")
	wm, _ := s.KVGet("github_sync_watermark")
	if wm != "2026-08-15T11:00:00Z" {
		t.Fatalf("watermark = %q", wm)
	}
}

func TestSyncReopenedRestoresFiled(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	s.InsertFinding(&store.Finding{Fingerprint: "fp1", Agent: "a", Category: "c",
		Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue("fp1", 20)
	s.SetFindingStatus("fp1", "fixed", "github")
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{issueJSON(20, "open", "", "", "2026-08-15T12:00:00Z")}
	SyncVerdicts(context.Background(), gh, s, "agent-scan")
	assertStatus(t, s, "fp1", "filed")
}

func TestSyncResolvesByFingerprintComment(t *testing.T) {
	s := testStore(t)
	run, _ := s.CreateRun("regular", "full")
	s.InsertFinding(&store.Finding{Fingerprint: "fpX", Agent: "a", Category: "c",
		Title: "t", Severity: "low", FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	// issue number unknown to the store (e.g. manually re-filed); body carries the fingerprint
	gh, fake := newSyncFake(t)
	fake.issues = []map[string]any{issueJSON(99, "closed", "not_planned",
		"", "2026-08-15T12:00:00Z", "text <!-- agents-fingerprint: fpX --> more")}
	SyncVerdicts(context.Background(), gh, s, "agent-scan")
	assertStatus(t, s, "fpX", "false_positive")
}
```

Helpers: `issueJSON(n int, state, reason, extraLabel, updated string, body ...string) map[string]any` builds the wire shape with labels `["agent-scan"]` plus `extraLabel` when non-empty; `assertStatus(t, s, fp, want)` fetches and compares.

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestSync` — Expected: FAIL (undefined: SyncVerdicts)

- [ ] **Step 3: Implement sync.go**

```go
package scan

import (
	"context"
	"regexp"
	"slices"
	"time"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/store"
)

var fpComment = regexp.MustCompile(`<!-- agents-fingerprint: ([0-9a-zA-Z]+) -->`)

const watermarkKey = "github_sync_watermark"

func SyncVerdicts(ctx context.Context, gh *github.Client, st *store.Store, label string) error {
	var since time.Time
	if wm, err := st.KVGet(watermarkKey); err != nil {
		return err
	} else if wm != "" {
		since, _ = time.Parse(time.RFC3339, wm)
	}
	issues, err := gh.ListUpdatedIssues(ctx, label, since)
	if err != nil {
		return err
	}
	var maxUpdated time.Time
	for _, is := range issues {
		f, err := st.FindingByIssue(is.Number)
		if err != nil {
			return err
		}
		if f == nil {
			if m := fpComment.FindStringSubmatch(is.Body); m != nil {
				if f, err = st.GetFinding(m[1]); err != nil {
					return err
				}
			}
		}
		if f == nil {
			continue // human-filed issue under our label; not ours
		}
		switch {
		case is.State == "closed" && is.StateReason == "not_planned",
			slices.Contains(is.Labels, "false-positive"):
			if f.Status != "false_positive" {
				if err := st.SetFindingStatus(f.Fingerprint, "false_positive", "github"); err != nil {
					return err
				}
			}
		case is.State == "closed" && is.StateReason == "completed":
			if f.Status != "fixed" {
				if err := st.SetFindingStatus(f.Fingerprint, "fixed", "github"); err != nil {
					return err
				}
			}
		case is.State == "open" && (f.Status == "fixed" || f.Status == "false_positive"):
			if err := st.SetFindingStatus(f.Fingerprint, "filed", "github"); err != nil {
				return err
			}
		}
		if is.UpdatedAt.After(maxUpdated) {
			maxUpdated = is.UpdatedAt
		}
	}
	if !maxUpdated.IsZero() {
		return st.KVSet(watermarkKey, maxUpdated.UTC().Format(time.RFC3339))
	}
	return nil
}
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/scan/` — Expected: PASS

```bash
git add internal/scan
git commit -m "feat: sync issue close reasons into finding verdicts"
```

---

### Task 13: Retrospective and skill files

**Files:**
- Create: `internal/scan/retro.go`, `internal/scan/retro_test.go`

**Interfaces:**
- Consumes: `runner.ExtractMarked` with `runner.SkillBegin`/`runner.SkillEnd`; store skill methods.
- Produces: `scan.Retrospective(ctx context.Context, triage runner.Runner, triageModel string, st *store.Store, deploymentDir, agent, profile, notes string, maxBytes int, gitCommit bool) error`. Behavior: reads `skills/<agent>/SKILL.md` (empty when absent); collects `ListRetroPending(agent)`; if there are no pending FPs AND notes is empty → returns nil without a model call (cost guard); otherwise builds the retro prompt, extracts the new skill between skill markers, enforces `maxBytes` (truncate at the last newline before the cap), writes the file (mkdir -p), records `AddSkillRevision(agent, content, diff, "retrospective")` where diff comes from `git diff --no-index --` between temp files of old and new (ignore its exit code 1, which means "differs"), clears retro-pending, and when `gitCommit` is true runs `git add` + `git commit -m "agents: update <agent> skill"` in the deployment dir (a commit failure is logged into the revision's diff field prefix, never fatal).

- [ ] **Step 1: Write failing tests**

```go
package scan

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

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

func TestRetrospectiveGitCommits(t *testing.T) {
	s := testStore(t)
	dir := t.TempDir()
	gitIn(t, dir, "init", "-b", "main") // helper: run git with test identity env
	triage := &runner.Fake{Queue: []string{"BEGIN_AGENTS_SKILL\nnew knowledge\nEND_AGENTS_SKILL"}}
	if err := Retrospective(context.Background(), triage, "m", s, dir,
		"security", "p", "notes", 32768, true); err != nil {
		t.Fatal(err)
	}
	out := gitIn(t, dir, "log", "--oneline")
	if !strings.Contains(out, "agents: update security skill") {
		t.Fatalf("log = %q", out)
	}
}
```

`gitIn(t, dir, args...)` mirrors Task 6's git helper (same env identity vars).

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestRetrospective` — Expected: FAIL (undefined: Retrospective)

- [ ] **Step 3: Implement retro.go**

```go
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
		if cut <= 0 {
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
		for _, args := range [][]string{{"add", rel}, {"commit", "-m", "agents: update " + agent + " skill"}} {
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
```

- [ ] **Step 4: Run tests, commit**

Run: `go test ./internal/scan/` — Expected: PASS

```bash
git add internal/scan
git commit -m "feat: retrospective step rewrites per-agent skill files"
```

---

### Task 14: Scan workflow orchestration, CLI, end-to-end test, example deployment

**Files:**
- Create: `internal/scan/workflow.go`, `internal/scan/workflow_test.go`, `cmd/agents/main.go`, `examples/basic/config.json`, `examples/basic/agents/security.md`, `examples/basic/agents/test-coverage.md`
- Modify: `README.md`

**Interfaces:**
- Consumes: everything above.
- Produces: `scan.Env{Dep *config.Deployment; Store *store.Store; Repo *gitrepo.Repo; GH *github.Client; Runners map[string]runner.Runner}`; `scan.BuildEnv(ctx context.Context, dep *config.Deployment) (*Env, func(), error)` (opens store at `var/agents.sqlite`, ensures clone at `var/repo`, builds runners from config, reads token from the configured env var, calls `Store.MarkInterrupted`); `scan.Run(ctx context.Context, env *Env, group, scopeOverride string, only string) (runID int64, err error)` (`only` filters to one agent, empty = all in group). CLI verbs: `scan`, `validate`, `version`.

- [ ] **Step 1: Write the failing end-to-end test**

```go
package scan

// TestEndToEnd drives the full loop with fake runners and a fake GitHub:
// scan files issues → verdict arrives → retro learns → second scan stays quiet.
func TestEndToEnd(t *testing.T) {
	// 1. Fixture repo (Task 6's makeOrigin pattern, one Go file with a "flaw").
	// 2. Deployment dir: config.json (schedules: {"regular": {"cron": "0 6 * * *", "scope": "full"}},
	//    one agent "security", runner "fake"), agents/security.md, empty skills/.
	// 3. env := &Env{...} built by hand: fake GitHub httptest server (reusing the
	//    Task 11/12 fake, capturing created issues), Runners: {"fake": fakeRunner}.
	//    fakeRunner queue: [scan report with 1 finding, retro skill output].
	//    Note: dedup's triage also uses the same fake — queue an "all new" answer
	//    between them. Order of queue entries = order of Run calls:
	//      scan report → triage all-new → retro skill.
	runID, err := Run(context.Background(), env, "regular", "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Assert: run state "done"; one issue created; finding status "filed";
	// skills/security/SKILL.md exists.

	// 4. Verdict: fake GitHub now reports that issue closed as not_planned.
	//    SyncVerdicts + a second Run with queue [scan report (same finding),
	//    retro skill v2]. NOTE: no triage entry — the exact fingerprint match
	//    skips before triage runs.
	// Assert: created-issues count still 1 (hard block worked);
	//    finding status stays "false_positive"; skill revision 2 exists.
}
```

Write this out fully (~120 lines) following the numbered comments — every helper already exists in the package's earlier test files.

- [ ] **Step 2: Run to verify failure**

Run: `go test ./internal/scan/ -run TestEndToEnd` — Expected: FAIL (undefined: Run, Env, BuildEnv)

- [ ] **Step 3: Implement workflow.go**

```go
package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/gitrepo"
	"github.com/satoru-falkon/agents/internal/runner"
	"github.com/satoru-falkon/agents/internal/store"
)

type Env struct {
	Dep     *config.Deployment
	Store   *store.Store
	Repo    *gitrepo.Repo
	GH      *github.Client
	Runners map[string]runner.Runner
}

func BuildEnv(ctx context.Context, dep *config.Deployment) (*Env, func(), error) {
	st, err := store.Open(filepath.Join(dep.Dir, "var", "agents.sqlite"))
	if err != nil {
		return nil, nil, err
	}
	if _, err := st.MarkInterrupted(); err != nil {
		st.Close()
		return nil, nil, err
	}
	repo, err := gitrepo.Ensure(ctx, dep.Config.Repo.CloneURL, filepath.Join(dep.Dir, "var", "repo"))
	if err != nil {
		st.Close()
		return nil, nil, err
	}
	token := os.Getenv(dep.Config.GitHub.TokenEnv)
	if token == "" {
		st.Close()
		return nil, nil, fmt.Errorf("environment variable %s is not set", dep.Config.GitHub.TokenEnv)
	}
	runners := map[string]runner.Runner{}
	for name, rc := range dep.Config.Runners {
		switch name {
		case "opencode":
			runners[name] = runner.NewOpencode(rc.Command)
		case "claude":
			runners[name] = runner.NewClaude(rc.Command)
		default:
			st.Close()
			return nil, nil, fmt.Errorf("unknown runner %q (supported: opencode, claude)", name)
		}
	}
	return &Env{Dep: dep, Store: st, Repo: repo,
		GH: github.New(dep.Config.Repo.GitHub, token), Runners: runners}, func() { st.Close() }, nil
}

type agentOutcome struct {
	agent  config.ResolvedAgent
	report *AgentReport
	err    error
}

func Run(ctx context.Context, env *Env, group, scopeOverride, only string) (int64, error) {
	cfg := &env.Dep.Config
	sched, ok := cfg.Schedules[group]
	if !ok {
		return 0, fmt.Errorf("unknown schedule group %q", group)
	}
	scope := sched.Scope
	if scopeOverride != "" {
		scope = scopeOverride
	}
	runID, err := env.Store.CreateRun(group, scope)
	if err != nil {
		return 0, err
	}
	fail := func(err error) (int64, error) {
		env.Store.FinishRun(runID, "failed", err.Error())
		return runID, err
	}

	// Verdicts first, so this run's dedup and retro see the latest feedback.
	if err := SyncVerdicts(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels[0]); err != nil {
		fmt.Fprintf(os.Stderr, "verdict sync: %v (continuing)\n", err)
	}

	env.Store.SetRunState(runID, "recon")
	snap, err := env.Repo.Snapshot(ctx, cfg.Repo.BaseBranch)
	if err != nil {
		return fail(err)
	}
	defer snap.Remove()
	env.Store.SetRunCommit(runID, snap.SHA)

	var scopeFiles []string
	if scope == "diff" {
		last, err := env.Store.LastSuccessfulCommit(group)
		if err != nil {
			return fail(err)
		}
		if last == "" || last == snap.SHA {
			if last == snap.SHA {
				env.Store.FinishRun(runID, "done", "")
				return runID, nil // nothing changed since last scan
			}
			scope = "full" // first run: no baseline
		} else if scopeFiles, err = env.Repo.ChangedFiles(ctx, last, snap.SHA); err != nil {
			return fail(err)
		}
	}

	env.Store.SetRunState(runID, "scanning")
	var agents []config.ResolvedAgent
	for _, a := range cfg.ResolvedAgents() {
		if a.Group == group && (only == "" || a.Name == only) {
			agents = append(agents, a)
		}
	}
	sem := make(chan struct{}, cfg.Scan.MaxParallelAgents)
	outcomes := make([]agentOutcome, len(agents))
	var wg sync.WaitGroup
	for i, a := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			outcomes[i] = runAgent(ctx, env, runID, a, snap.Dir, scope, scopeFiles)
		}()
	}
	wg.Wait()

	env.Store.SetRunState(runID, "deduping")
	triage := env.Runners[cfg.Triage.Runner]
	anyFailed := false
	for _, o := range outcomes {
		if o.err != nil {
			anyFailed = true
			continue
		}
		decisions, err := Dedup(ctx, env.Store, triage, cfg.Triage.Model, runID, o.agent.Name, o.report.Findings)
		if err != nil {
			anyFailed = true
			continue
		}
		env.Store.SetRunState(runID, "filing")
		if err := FileDecisions(ctx, env.GH, env.Store, cfg.GitHub.IssueLabels,
			o.agent.Name, o.agent.Runner, o.agent.Model, runID, decisions); err != nil {
			anyFailed = true
		}
	}

	env.Store.SetRunState(runID, "retrospective")
	for _, o := range outcomes {
		notes := ""
		if o.report != nil {
			notes = o.report.Notes
		}
		profile, _ := os.ReadFile(filepath.Join(env.Dep.Dir, o.agent.ProfilePath))
		if err := Retrospective(ctx, triage, cfg.Triage.Model, env.Store, env.Dep.Dir,
			o.agent.Name, string(profile), notes, cfg.Skills.MaxBytes, cfg.Skills.GitCommit); err != nil {
			fmt.Fprintf(os.Stderr, "retrospective %s: %v (run degrades to partial)\n", o.agent.Name, err)
			anyFailed = true
		}
	}

	if days := cfg.Retention.FinishedRunDays; days > 0 {
		env.Store.PruneFinishedRuns(days)
	}
	state := "done"
	if anyFailed {
		state = "partial"
	}
	env.Store.FinishRun(runID, state, "")
	return runID, nil
}

func runAgent(ctx context.Context, env *Env, runID int64, a config.ResolvedAgent,
	snapDir, scope string, scopeFiles []string) agentOutcome {

	arID, err := env.Store.CreateAgentRun(runID, a.Name, a.Model)
	if err != nil {
		return agentOutcome{agent: a, err: err}
	}
	profile, err := os.ReadFile(filepath.Join(env.Dep.Dir, a.ProfilePath))
	if err != nil {
		env.Store.FinishAgentRun(arID, "failed", 0, "", err.Error(), "")
		return agentOutcome{agent: a, err: err}
	}
	skill := ""
	if b, err := os.ReadFile(filepath.Join(env.Dep.Dir, "skills", a.Name, "SKILL.md")); err == nil {
		skill = string(b)
	}
	prompt := BuildScanPrompt(PromptInput{Profile: string(profile), Skill: skill,
		Scope: scope, ScopeFiles: scopeFiles,
		MaxFindings: env.Dep.Config.Scan.MaxFindingsPerAgentPerRun})

	report, raw, err := askWithRetry(ctx, env.Runners[a.Runner], prompt, a, snapDir)
	if err != nil {
		env.Store.FinishAgentRun(arID, "failed", 0, "", err.Error(), raw)
		return agentOutcome{agent: a, err: err}
	}
	env.Store.FinishAgentRun(arID, "done", len(report.Findings), report.Notes, "", raw)
	return agentOutcome{agent: a, report: report}
}

func askWithRetry(ctx context.Context, r runner.Runner, prompt string,
	a config.ResolvedAgent, snapDir string) (*AgentReport, string, error) {

	res, err := r.Run(ctx, runner.RunRequest{Prompt: prompt, Model: a.Model,
		WorkDir: snapDir, Timeout: a.Timeout})
	if err != nil {
		return nil, "", err
	}
	report, perr := parseFromRaw(res.RawOutput)
	if perr == nil {
		return report, res.RawOutput, nil
	}
	retryPrompt := prompt + "\n\nYour previous output could not be parsed: " + perr.Error() +
		"\nAnswer again with ONLY the corrected JSON between the markers."
	res2, err := r.Run(ctx, runner.RunRequest{Prompt: retryPrompt, Model: a.Model,
		WorkDir: snapDir, Timeout: a.Timeout})
	if err != nil {
		return nil, res.RawOutput, err
	}
	report, perr = parseFromRaw(res2.RawOutput)
	if perr != nil {
		return nil, res2.RawOutput, perr
	}
	return report, res2.RawOutput, nil
}

func parseFromRaw(raw string) (*AgentReport, error) {
	data, err := runner.ExtractJSON(raw)
	if err != nil {
		return nil, err
	}
	return ParseReport(data)
}
```

`json` import is used by earlier files in the package; drop it here if unused.

- [ ] **Step 4: Run the end-to-end test until green**

Run: `go test ./internal/scan/ -run TestEndToEnd -v` — Expected: PASS. Then the whole suite: `go test ./...` — Expected: PASS.

- [ ] **Step 5: Implement the CLI**

`cmd/agents/main.go`:

```go
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/satoru-falkon/agents/internal/config"
	"github.com/satoru-falkon/agents/internal/scan"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	switch os.Args[1] {
	case "scan":
		fs := flag.NewFlagSet("scan", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		group := fs.String("group", "regular", "schedule group to run")
		scope := fs.String("scope", "", "override scope: diff or full")
		only := fs.String("agent", "", "run a single agent by name")
		fs.Parse(os.Args[2:])
		dep := mustLoad(*dir)
		env, closeEnv, err := scan.BuildEnv(ctx, dep)
		if err != nil {
			fatal(err)
		}
		defer closeEnv()
		runID, err := scan.Run(ctx, env, *group, *scope, *only)
		if err != nil {
			fatal(fmt.Errorf("run #%d: %w", runID, err))
		}
		fmt.Printf("run #%d finished\n", runID)
	case "validate":
		fs := flag.NewFlagSet("validate", flag.ExitOnError)
		dir := fs.String("deployment", "", "deployment directory (required)")
		fs.Parse(os.Args[2:])
		mustLoad(*dir)
		fmt.Println("configuration valid")
	case "version":
		fmt.Println(version)
	default:
		usage()
	}
}

func mustLoad(dir string) *config.Deployment {
	if dir == "" {
		fatal(fmt.Errorf("--deployment is required"))
	}
	dep, err := config.Load(dir)
	if err != nil {
		fatal(err)
	}
	return dep
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func usage() {
	fmt.Fprintln(os.Stderr, `usage: agents <scan|validate|version> [flags]
  scan     --deployment <dir> [--group g] [--scope diff|full] [--agent name]
  validate --deployment <dir>
  version`)
	os.Exit(2)
}
```

Verify: `go build ./... && go run ./cmd/agents version` prints `dev`, and `go run ./cmd/agents scan` with no flags prints the `--deployment is required` error.

- [ ] **Step 6: Example deployment and README**

`examples/basic/config.json`: copy the Task 1 fixture, change repo to a placeholder the reader must edit, and add a second agent `test-coverage`. `examples/basic/agents/security.md`:

```markdown
You are a security reviewer for this repository. Look for: injection risks,
authentication/authorization gaps, secrets in code, unsafe deserialization,
and missing input validation at trust boundaries. Report only what you can
evidence with specific code.
```

`examples/basic/agents/test-coverage.md`:

```markdown
You are a test-coverage reviewer. Find recently changed behavior with no
corresponding test, tests that assert nothing meaningful, and error paths
that are never exercised. Report only concrete gaps with the exact
untested code path.
```

`README.md`: replace the stub with — what the project does (three sentences: scheduled specialist AI scans → deduplicated GitHub issues → learns from your close reasons), a quickstart (`go install github.com/satoru-falkon/agents/cmd/agents@latest`, copy `examples/basic`, edit `config.json`, `export AGENTS_GITHUB_TOKEN=…`, `agents validate`, `agents scan --deployment .`), a cron example (`0 6,18 * * * agents scan --deployment /path/to/deployment`), the feedback-loop explanation (close as *not planned* = false positive = the agent learns), and a link to `docs/specs/2026-08-15-scanner-engine-design.md`. Domain-clean rule applies.

- [ ] **Step 7: Full verification and final commit**

```bash
gofmt -l . && go vet ./... && go test ./...
git add cmd examples README.md internal
git commit -m "feat: scan workflow orchestration, CLI, and example deployment"
```

Expected: `gofmt -l` prints nothing, vet clean, all tests PASS.

---

## Post-plan notes

- **Plan 2 (daemon)** covers the spec's remaining sections: `agents serve` (cron scheduler + sync poller loop), the embedded dashboard (§10: auth, SSE, views, actions, `admin create`), and dashboard-driven manual FP overrides. Write it after this plan lands, following the same spec.
- **Live smoke test** (manual, after Plan 1): point a scratch deployment at a small public repo you own with `runner: claude` or `opencode`, run `agents scan`, verify an issue appears, close it as not-planned, re-scan, verify silence and a skill update.
