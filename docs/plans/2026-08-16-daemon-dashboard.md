# Daemon + Dashboard Implementation Plan (Plan 2)

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Turn the one-shot `agents scan` engine into a long-running service: `agents serve` (cron scheduler + verdict-sync poller), an embedded authenticated dashboard with live updates, `agents admin create`, Docker packaging, and the three behaviors Plan 1 deferred.

**Architecture:** The scheduler wraps the existing `scan.Run` in a single-flight loop driven by robfig/cron; the dashboard is a stdlib `net/http` server with embedded `html/template` views, Argon2id-hashed admins, hashed session tokens, CSRF-protected mutations, and SSE live updates implemented as a server-side DB poller that broadcasts change events (no coupling into the workflow — the DB is already the source of truth, and polling it keeps SSE crash-safe). Docker ships a node-based runtime image so the opencode/claude CLIs are available in-container.

**Tech Stack:** Go ≥1.25 (as pinned by go.mod), stdlib HTTP, `robfig/cron/v3` (already a dep), `modernc.org/sqlite` (already a dep), NEW deps: `golang.org/x/crypto` (argon2) and `golang.org/x/term` (password prompt).

**Spec:** `docs/specs/2026-08-15-scanner-engine-design.md` — §4 (serve/admin verbs), §10 (dashboard), §11 (admins/sessions/audit tables, retention), §12 (skipped ticks visible). Docker packaging and the carried-over items were user-directed amendments recorded in Plan 1's execution; this plan is their spec of record.

## Global Constraints

- Module `github.com/satoru-falkon/agents`; go directive stays as go.mod has it (1.25.0).
- Allowed dependencies after this plan: `modernc.org/sqlite`, `github.com/robfig/cron/v3`, `golang.org/x/crypto`, `golang.org/x/term` (+ their transitive closure). Nothing else.
- **Domain-clean rule:** no references to any real company, product, or private repository anywhere — code, tests, fixtures, examples, docs, commit messages.
- Dashboard security invariants (spec §10): no CDN/external assets; CSP `default-src 'self'`; `X-Frame-Options: DENY`; session cookie `HttpOnly` + `SameSite=Lax` (+ `Secure` per `dashboard.cookie_secure`); session tokens random ≥32 bytes stored only as SHA-256; CSRF token required on every mutation; per-IP login rate limit; all operator actions audited.
- Migrations: new numbered files under `internal/store/migrations/` only (`0002_...`, `0003_...`); never edit `0001_init.sql`.
- Conventional commits; `gofmt -l` empty, `go vet ./...` clean, full `go test ./...` green before every commit.
- Admin passwords: minimum 12 characters; Argon2id with time=1, memory=64MiB, threads=4, keyLen=32, 16-byte random salt, encoded in standard `$argon2id$v=19$m=65536,t=1,p=4$<b64salt>$<b64hash>` form.

---

### Task 1: Carried-over workflow fixes (live agent rows, dedup warnings, quiet-repo maintenance)

**Files:**
- Create: `internal/store/migrations/0002_run_warnings.sql`
- Modify: `internal/store/runs.go`, `internal/scan/dedup.go`, `internal/scan/filing.go`, `internal/scan/workflow.go`
- Test: `internal/store/domain_test.go`, `internal/scan/dedup_test.go`, `internal/scan/filing_test.go`, `internal/scan/workflow_test.go`

**Interfaces:**
- Consumes: everything from Plan 1.
- Produces (later tasks rely on these):
  - `store.AppendRunWarning(id int64, warning string) error` — appends `warning + "\n"` to `runs.warnings`.
  - `store.RecordSkippedRun(group, scope, reason string) (int64, error)` — inserts a run with `state='skipped'`, `error=reason`, `finished_at=now()`.
  - `(*Store).FinishAgentRun(id int64, state, model string, findingsCount int, notes, errMsg, rawOutput string) error` — NEW `model` param (empty string = leave column as created).
  - `scan.Dedup(...)` now returns `([]Decision, []string, error)` — second value is non-fatal warnings (triage fail-open).
  - `scan.RetryPendingFilings(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string) error` — files ALL agents' `pending_file` findings (labels rebuilt from each finding's stored agent+severity, body via `IssueBody` with `runnerName="retry"`, `model="previous"`, runID 0 → attribution line reads "in a retry pass"); `FileDecisions` loses its internal retry loop and its final `agent`-scoped retry parameters stay otherwise unchanged.
  - Workflow behavior: `runAgent` calls `CreateAgentRun` at START (state `running`, planned primary model) and `FinishAgentRun` with the model that actually answered; the `last == snap.SHA` quiet-repo path becomes a **maintenance run**: verdict sync already ran → `RetryPendingFilings` → `Retrospective` for every agent with retro-pending findings (profile loaded per agent, empty notes) → prune → finish `done`.

- [ ] **Step 1: Migration + store tests**

`internal/store/migrations/0002_run_warnings.sql`:

```sql
ALTER TABLE runs ADD COLUMN warnings TEXT NOT NULL DEFAULT '';
```

Add to `internal/store/domain_test.go`:

```go
func TestAppendRunWarningAndSkippedRun(t *testing.T) {
	s := openTest(t)
	id, _ := s.CreateRun("regular", "diff")
	if err := s.AppendRunWarning(id, "triage failed"); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendRunWarning(id, "second"); err != nil {
		t.Fatal(err)
	}
	var w string
	s.DB.QueryRow(`SELECT warnings FROM runs WHERE id = ?`, id).Scan(&w)
	if w != "triage failed\nsecond\n" {
		t.Fatalf("warnings = %q", w)
	}
	sid, err := s.RecordSkippedRun("regular", "diff", "scan already active")
	if err != nil {
		t.Fatal(err)
	}
	var state, reason string
	var finished *string
	s.DB.QueryRow(`SELECT state, error, finished_at FROM runs WHERE id = ?`, sid).Scan(&state, &reason, &finished)
	if state != "skipped" || reason != "scan already active" || finished == nil {
		t.Fatalf("skipped run: %s %s %v", state, reason, finished)
	}
	if sha, _ := s.LastSuccessfulCommit("regular"); sha != "" {
		t.Fatal("skipped run must not count as successful")
	}
}

func TestFinishAgentRunModel(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	ar, _ := s.CreateAgentRun(run, "security", "planned-model")
	if err := s.FinishAgentRun(ar, "done", "actual-model", 2, "n", "", "raw"); err != nil {
		t.Fatal(err)
	}
	var m string
	s.DB.QueryRow(`SELECT model FROM agent_runs WHERE id = ?`, ar).Scan(&m)
	if m != "actual-model" {
		t.Fatalf("model = %q", m)
	}
	ar2, _ := s.CreateAgentRun(run, "security", "planned-model")
	s.FinishAgentRun(ar2, "failed", "", 0, "", "boom", "")
	s.DB.QueryRow(`SELECT model FROM agent_runs WHERE id = ?`, ar2).Scan(&m)
	if m != "planned-model" {
		t.Fatalf("empty model must keep created value, got %q", m)
	}
}
```

- [ ] **Step 2: Run store tests to verify failure** — `go test ./internal/store/` → FAIL (undefined methods / wrong arity).

- [ ] **Step 3: Implement store changes**

`AppendRunWarning`: `UPDATE runs SET warnings = warnings || ? WHERE id = ?` with `warning + "\n"`. `RecordSkippedRun`: single INSERT with `state='skipped'`, `error=reason`, `started_at=now(), finished_at=now()`. `FinishAgentRun` gains `model string` after `state`; SQL becomes `UPDATE agent_runs SET state=?, model=CASE WHEN ?='' THEN model ELSE ? END, findings_count=?, notes=?, error=?, raw_output=?, finished_at=? WHERE id=?` (bind model twice). Fix the one existing `FinishAgentRun` call in `workflow.go` and any in tests as part of Step 5.

- [ ] **Step 4: Run store tests to verify pass** — `go test ./internal/store/` → PASS.

- [ ] **Step 5: Dedup warnings + RetryPendingFilings + workflow (tests first)**

In `internal/scan/dedup_test.go`, update every `Dedup(...)` call site to the three-value form and extend the fail-open test:

```go
func TestDedupTriageFailureFilesAnyway(t *testing.T) {
	// ...existing setup...
	dec, warns, err := Dedup(context.Background(), s, triage, "m", run, "security",
		[]Finding{mkFinding("t", "h")})
	if err != nil {
		t.Fatal(err)
	}
	if dec[0].Action != "file" {
		t.Fatalf("triage failure must fail open (file), got %+v", dec[0])
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "triage") {
		t.Fatalf("warnings = %v", warns)
	}
}
```

All other Dedup tests assert `len(warns) == 0`. In `internal/scan/filing_test.go`: `TestFileDecisionsRetriesPendingFile` now calls `RetryPendingFilings(ctx, gh, s, []string{"agent-scan"})` instead of relying on `FileDecisions`' internal retry, and a new assertion verifies pending findings of a *different* agent are also filed in the same call. In `internal/scan/workflow_test.go` add:

```go
func TestQuietRepoMaintenanceRun(t *testing.T) {
	// Arrange a full e2e-style env (reuse TestEndToEnd's helpers) where:
	//  - run 1 completes normally (finding filed),
	//  - the fake GitHub then reports the issue closed as not_planned,
	//  - a second pending_file finding for the same agent is seeded directly
	//    in the store (simulating an earlier filing failure),
	//  - NO new commit is added to the origin repo.
	// Fake runner queue for run 2: [retro skill v2] only (no scan, no triage).
	// Act: second Run() with the same group.
	// Assert: run state "done"; the seeded pending_file finding now has an
	// issue number (RetryPendingFilings ran); skill revision 2 exists
	// (retro-pending FP was consumed); no agent_runs rows for run 2.
}
```

Write it out fully (~70 lines) with the package's existing helpers. Also update `TestRunFallbackAttribution` for the new `FinishAgentRun` arity if it queries columns, and assert `agent_runs.state` is `running` mid-flight is NOT required (single-threaded test can't observe it) — instead assert a row exists with state `done` and the fallback model, as before.

- [ ] **Step 6: Verify failure, implement, verify pass**

Run `go test ./internal/scan/` → FAIL. Implement: `Dedup` collects `warnings []string` (the nearDuplicates error becomes `warnings = append(warnings, fmt.Sprintf("triage dedup failed (filing candidates as new): %v", err))` — keep the stderr line too); `FileDecisions` drops its trailing pending-retry loop; new `RetryPendingFilings` in `filing.go`:

```go
func RetryPendingFilings(ctx context.Context, gh *github.Client, st *store.Store, baseLabels []string) error {
	pending, err := st.ListFindingsByStatus("pending_file")
	if err != nil {
		return err
	}
	var firstErr error
	for _, p := range pending {
		if p.IssueNumber != 0 {
			continue
		}
		var files []FileRef
		_ = json.Unmarshal([]byte(p.FilesJSON), &files)
		f := Finding{Title: p.Title, Severity: p.Severity, Category: p.Category,
			Files: files, Evidence: p.Evidence, Recommendation: p.Recommendation}
		labels := append(append([]string{}, baseLabels...), "agent:"+p.Agent, "severity:"+p.Severity)
		if err := gh.EnsureLabels(ctx, labels); err != nil {
			if firstErr == nil { firstErr = err }
			continue
		}
		n, err := gh.CreateIssue(ctx, p.Title, IssueBody(f, p.Fingerprint, p.Agent, "retry", "previous", 0), labels)
		if err != nil {
			if firstErr == nil { firstErr = err }
			continue
		}
		if err := st.SetFindingIssue(p.Fingerprint, n); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
```

Workflow: after each agent's `FileDecisions`, call `env.Store.AppendRunWarning(runID, w)` for each dedup warning; call `RetryPendingFilings` once per run after the outcomes loop; replace the quiet-repo early return with the maintenance sequence described in Interfaces; `runAgent` restructured to create-at-start/finish-at-end. `IssueBody` gets one small change to support runID 0: when `runID == 0` the attribution line reads `Reported by agent `+"`%s`"+` (%s, model `+"`%s`"+`) in a retry pass.` — adjust its test accordingly.

Run `go test ./...` → PASS.

- [ ] **Step 7: Commit**

```bash
git add internal/store internal/scan
git commit -m "feat: live agent rows, dedup warnings, quiet-repo maintenance runs"
```

---

### Task 2: Scheduler and `agents serve`

**Files:**
- Create: `internal/sched/sched.go`, `internal/sched/sched_test.go`
- Modify: `cmd/agents/main.go`

**Interfaces:**
- Consumes: `scan.Env`, `scan.Run`, `scan.SyncVerdicts`, `store.RecordSkippedRun`, `store.KVGet/KVSet`.
- Produces:
  - `sched.New(env *scan.Env) *Sched`
  - `(*Sched).Start(ctx context.Context) error` — registers one cron entry per schedule group (`cron.ParseStandard`), starts the sync-poller ticker (`github.sync_interval_minutes`, min 1), blocks until ctx done, then stops cron and waits for an active scan to finish.
  - `(*Sched).Trigger(group, scope string) (int64, error)` — runs a scan now in a goroutine; returns `ErrBusy` if one is active; returns the run id via an immediately-created… NO — keep it simple and synchronous-safe: `Trigger` returns `error` only (`ErrBusy` or nil after the goroutine is launched). Later tasks only need the error.
  - `(*Sched).CancelActive()` — cancels the in-flight scan's context (no-op when idle).
  - `(*Sched).Paused() bool` / `(*Sched).SetPaused(p bool) error` — backed by kv key `scheduler_paused` (`"1"`/`"0"`).
  - `sched.ErrBusy = errors.New("a scan is already running")`
  - Single-flight: a `sync.Mutex`-guarded `active` flag; a cron tick or Trigger while active → `RecordSkippedRun(group, scope, "scan already active")`; a tick while paused → `RecordSkippedRun(group, scope, "scheduler paused")`.

- [ ] **Step 1: Write failing tests**

```go
package sched

import (
	"context"
	"testing"
	"time"
)

// newTestSched builds a real Env exactly the way workflow_test.go's e2e
// helper does (fixture origin repo, fake GitHub server, fake runner with a
// queue for one full scan), but with schedules {"regular": {cron "0 6 * * *",
// scope "full"}}. Reuse/adapt that helper; ~40 lines.

func TestTriggerRunsAndSingleFlights(t *testing.T) {
	s, env := newTestSched(t) // fake runner queue: scan report + retro skill
	if err := s.Trigger("regular", ""); err != nil {
		t.Fatal(err)
	}
	// Second trigger while the first is (very likely) still active is
	// either ErrBusy or, if the first already finished, nil — poll the DB
	// instead for the deterministic assertion:
	waitFor(t, 5*time.Second, func() bool {
		runs := listRuns(t, env) // helper: SELECT id,state FROM runs
		return len(runs) >= 1 && (runs[0].State == "done" || runs[0].State == "partial")
	})
}

func TestTriggerWhileActiveRecordsSkipped(t *testing.T) {
	s, env := newTestSched(t)
	// fake runner that blocks until released (Fake with a slow wrapper):
	release := makeBlockingRunner(env) // swaps env.Runners["fake"] for one that waits
	s.Trigger("regular", "")
	waitFor(t, 2*time.Second, func() bool { return activeState(t, env) }) // a run row exists, not finished
	if err := s.Trigger("regular", ""); err != ErrBusy {
		t.Fatalf("want ErrBusy, got %v", err)
	}
	release()
	waitFor(t, 5*time.Second, func() bool {
		return countRunsByState(t, env, "skipped") == 1
	})
}

func TestPausedTickRecordsSkipped(t *testing.T) {
	s, env := newTestSched(t)
	s.SetPaused(true)
	s.tick("regular") // exported-for-test lowercase call within package
	if n := countRunsByState(t, env, "skipped"); n != 1 {
		t.Fatalf("skipped = %d", n)
	}
	if !s.Paused() {
		t.Fatal("paused flag lost")
	}
}
```

Implement the small helpers (`waitFor`, `listRuns`, `countRunsByState`, `activeState`, `makeBlockingRunner` — a Runner wrapper whose Run blocks on a channel) in `sched_test.go`.

- [ ] **Step 2: Verify failure** — `go test ./internal/sched/` → FAIL.

- [ ] **Step 3: Implement sched.go**

```go
package sched

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/satoru-falkon/agents/internal/scan"
)

var ErrBusy = errors.New("a scan is already running")

type Sched struct {
	env    *scan.Env
	mu     sync.Mutex
	active bool
	cancel context.CancelFunc // active scan's cancel; nil when idle
	wg     sync.WaitGroup
}

func New(env *scan.Env) *Sched { return &Sched{env: env} }

func (s *Sched) Start(ctx context.Context) error {
	c := cron.New()
	for group, sc := range s.env.Dep.Config.Schedules {
		g := group
		if _, err := c.AddFunc(sc.Cron, func() { s.tick(g) }); err != nil {
			return fmt.Errorf("schedule %q: %w", g, err)
		}
	}
	c.Start()
	interval := time.Duration(s.env.Dep.Config.GitHub.SyncIntervalMinutes) * time.Minute
	if interval < time.Minute {
		interval = 15 * time.Minute
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	s.syncOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			<-c.Stop().Done()
			s.wg.Wait()
			return nil
		case <-tick.C:
			s.syncOnce(ctx)
		}
	}
}

func (s *Sched) syncOnce(ctx context.Context) {
	labels := s.env.Dep.Config.GitHub.IssueLabels
	if err := scan.SyncVerdicts(ctx, s.env.GH, s.env.Store, labels[0]); err != nil {
		fmt.Fprintf(os.Stderr, "verdict sync: %v\n", err)
	}
}

func (s *Sched) tick(group string) {
	if s.Paused() {
		s.env.Store.RecordSkippedRun(group, "", "scheduler paused")
		return
	}
	if err := s.Trigger(group, ""); errors.Is(err, ErrBusy) {
		s.env.Store.RecordSkippedRun(group, "", "scan already active")
	}
}

func (s *Sched) Trigger(group, scope string) error {
	s.mu.Lock()
	if s.active {
		s.mu.Unlock()
		return ErrBusy
	}
	s.active = true
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			s.active, s.cancel = false, nil
			s.mu.Unlock()
			cancel()
		}()
		if _, err := scan.Run(ctx, s.env, group, scope, ""); err != nil {
			fmt.Fprintf(os.Stderr, "scan %s: %v\n", group, err)
		}
	}()
	return nil
}

func (s *Sched) CancelActive() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		s.cancel()
	}
}

func (s *Sched) Paused() bool {
	v, _ := s.env.Store.KVGet("scheduler_paused")
	return v == "1"
}

func (s *Sched) SetPaused(p bool) error {
	v := "0"
	if p {
		v = "1"
	}
	return s.env.Store.KVSet("scheduler_paused", v)
}
```

Note `tick` records skipped runs with the group's configured scope: fetch it (`s.env.Dep.Config.Schedules[group].Scope`) instead of `""` — write it that way.

- [ ] **Step 4: Verify pass** — `go test ./internal/sched/` then `go test ./...` → PASS.

- [ ] **Step 5: Wire `serve` verb (dashboard comes in Task 6; start scheduler only for now)**

In `cmd/agents/main.go` add case `"serve"`: flags `--deployment` (required). Body: `mustLoad`, `scan.BuildEnv`, `sched.New(env).Start(ctx)` (ctx already cancels on SIGINT/SIGTERM). Print one startup line: `fmt.Printf("agents serve: scheduler running (%d groups), Ctrl-C to stop\n", len(dep.Config.Schedules))`. Verify manually: `go run ./cmd/agents serve` without flags errors; usage text gains the serve line.

- [ ] **Step 6: Commit**

```bash
git add internal/sched cmd/agents
git commit -m "feat: cron scheduler, sync poller, and agents serve"
```

---

### Task 3: Store — admins, sessions, audit, dashboard queries

**Files:**
- Create: `internal/store/migrations/0003_admin.sql`, `internal/store/admin.go`, `internal/store/dashboard.go`
- Test: `internal/store/admin_test.go`

**Interfaces:**
- Produces (all on `*Store`):
  - `CreateAdmin(username, passwordHash string) error` (UNIQUE violation → wrapped error)
  - `GetAdmin(username string) (id int64, passwordHash string, err error)` — `(0, "", nil)` when absent
  - `CreateSession(tokenHash string, adminID int64, csrfToken string, expiresAt time.Time) error`
  - `GetSession(tokenHash string) (*Session, error)` — nil when absent OR expired; `Session{TokenHash string; AdminID int64; Username string; CSRFToken string; ExpiresAt time.Time}` (Username joined from admins)
  - `DeleteSession(tokenHash string) error`; `PruneSessions() (int64, error)` (deletes expired)
  - `AddAudit(admin, action, detail string) error`; `ListAudit(limit int) ([]AuditEntry, error)`; `AuditEntry{Admin, Action, Detail, CreatedAt string}`
  - `RunRow{ID int64; Group, Scope, CommitSHA, State, Error, Warnings, StartedAt string; FinishedAt string /*empty when nil*/}`; `ListRuns(limit int) ([]RunRow, error)` (newest first); `GetRun(id int64) (*RunRow, error)` (nil when absent)
  - `AgentRunRow{ID int64; Agent, State, Model string; FindingsCount int; Notes, Error, StartedAt, FinishedAt string}`; `ListAgentRunsByRun(runID int64) ([]AgentRunRow, error)`
  - `ListFindings(status, agent string, limit int) ([]Finding, error)` — empty string filter = all; newest `updated_at` first
  - `ListSkillAgents() ([]string, error)` (distinct agents in skill_revisions); `ListSkillRevisions(agent string) ([]SkillRevision, error)` newest first; `SkillRevision{Revision int; Content, Diff, Trigger, CreatedAt string}`; `GetSkillRevision(agent string, revision int) (*SkillRevision, error)` nil when absent

- [ ] **Step 1: Migration**

`internal/store/migrations/0003_admin.sql`:

```sql
CREATE TABLE admins (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  username TEXT NOT NULL UNIQUE,
  password_hash TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE sessions (
  token_hash TEXT PRIMARY KEY,
  admin_id INTEGER NOT NULL REFERENCES admins(id),
  csrf_token TEXT NOT NULL,
  expires_at TEXT NOT NULL,
  created_at TEXT NOT NULL
);
CREATE TABLE audit_log (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  admin TEXT NOT NULL,
  action TEXT NOT NULL,
  detail TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
```

- [ ] **Step 2: Write failing tests**

`internal/store/admin_test.go` — cover: create+get admin roundtrip and absent → `(0,"",nil)`; duplicate username errors; session roundtrip incl. Username join; expired session → nil (insert with `expiresAt` in the past); `PruneSessions` removes it; `DeleteSession`; audit add+list order; `ListRuns` ordering + `FinishedAt` empty for unfinished; `ListFindings` with each filter; skill revisions listing + `GetSkillRevision` absent → nil. Write every test out (~120 lines, same style as domain_test.go, reuse `openTest`).

- [ ] **Step 3: Verify failure** — `go test ./internal/store/` → FAIL.

- [ ] **Step 4: Implement** `admin.go` + `dashboard.go` in the established store style (parameterized SQL, `errors.Is(sql.ErrNoRows)` → nil/zero returns, `now()` timestamps, expired check in Go: parse `expires_at` RFC3339 and compare `time.Now().UTC()`).

- [ ] **Step 5: Verify pass, commit**

```bash
git add internal/store
git commit -m "feat: admin, session, audit, and dashboard query persistence"
```

---

### Task 4: Password hashing and `agents admin create`

**Files:**
- Create: `internal/dash/password.go`, `internal/dash/password_test.go`
- Modify: `cmd/agents/main.go`, `go.mod` (new deps)

**Interfaces:**
- Produces: `dash.HashPassword(pw string) (string, error)` (rejects len < 12 with error containing "12"); `dash.VerifyPassword(pw, encoded string) bool` (constant-time compare; false on any malformed encoding); CLI verb `admin create <username> --deployment <dir>` reading the password from env `AGENTS_ADMIN_PASSWORD` or, when unset and stdin is a terminal, an echo-free prompt via `golang.org/x/term`.

- [ ] **Step 1: Failing tests**

```go
package dash

import "testing"

func TestHashVerifyRoundtrip(t *testing.T) {
	h, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("correct-horse-battery", h) {
		t.Fatal("verify failed")
	}
	if VerifyPassword("wrong-password-here", h) {
		t.Fatal("wrong password verified")
	}
}

func TestHashRejectsShort(t *testing.T) {
	if _, err := HashPassword("short"); err == nil {
		t.Fatal("want error for <12 chars")
	}
}

func TestVerifyMalformed(t *testing.T) {
	for _, bad := range []string{"", "$argon2id$", "$argon2id$v=19$m=65536,t=1,p=4$!!$!!"} {
		if VerifyPassword("whatever-password", bad) {
			t.Fatalf("malformed %q verified", bad)
		}
	}
}
```

- [ ] **Step 2: Verify failure**, then implement:

```go
package dash

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"strings"

	"golang.org/x/crypto/argon2"
)

const (
	argonTime    = 1
	argonMemory  = 64 * 1024
	argonThreads = 4
	argonKeyLen  = 32
)

func HashPassword(pw string) (string, error) {
	if len(pw) < 12 {
		return "", fmt.Errorf("password must be at least 12 characters")
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

func VerifyPassword(pw, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, t, m, p, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}
```

`go get golang.org/x/crypto golang.org/x/term && go mod tidy`.

- [ ] **Step 3: CLI verb.** In main.go: `case "admin"` requires `os.Args[2] == "create"` and a username arg; flags after; password from `AGENTS_ADMIN_PASSWORD` else `term.ReadPassword(int(os.Stdin.Fd()))` after printing `Password: ` (error out if stdin isn't a terminal and env unset). Open the store via `store.Open(filepath.Join(dir, "var", "agents.sqlite"))` directly (no BuildEnv — no token needed), `dash.HashPassword`, `st.CreateAdmin`. Print `administrator %q created`. Manual verify: `AGENTS_ADMIN_PASSWORD=short` errors; a 12+ char password against a temp deployment works.

- [ ] **Step 4: Full suite, commit**

```bash
git add internal/dash cmd/agents go.mod go.sum
git commit -m "feat: argon2id password hashing and agents admin create"
```

---

### Task 5: Auth layer — login, sessions, CSRF, rate limit

**Files:**
- Create: `internal/dash/auth.go`, `internal/dash/auth_test.go`

**Interfaces:**
- Consumes: Task 3 store methods, Task 4 password functions, `config.DashboardConfig`.
- Produces:
  - `dash.Auth{St *store.Store; Cfg config.DashboardConfig}` with methods:
  - `(*Auth).HandleLogin(w, r)` — GET renders the login form (template from Task 6's set; until Task 6 lands use a minimal inline `html/template` kept in auth.go and moved later — NO, avoid churn: define the login template in this task in `templates/login.html` and the template loader `loadTemplates()` here; Task 6 adds more files to the same directory); POST verifies credentials, on success creates a session (32-byte `crypto/rand` token, cookie value = raw token base64, DB stores SHA-256 hex; CSRF token likewise 32-byte random hex stored on the session), sets cookie `agents_session` (`HttpOnly`, `SameSite=Lax`, `Secure` per cfg, `Path=/`, `MaxAge` from `session_ttl_hours`), audits `login`, redirects `/`.
  - `(*Auth).HandleLogout(w, r)` — POST only, CSRF-checked, deletes session, clears cookie, audits.
  - `(*Auth).Middleware(next http.Handler) http.Handler` — resolves the session (hash cookie value, `GetSession`), stores `*store.Session` in the request context (`dash.SessionFrom(ctx)`), redirects unauthenticated page requests to `/login` (302) and returns 401 for `/events` and any `Accept: text/event-stream` or POST.
  - `(*Auth).RequireCSRF(next http.Handler) http.Handler` — for POSTs: form value `csrf` must equal the session's token AND, when `r.Header.Get("Origin")` is non-empty, it must equal `Cfg.Origin`; violations → 403, audited as `csrf_reject`.
  - Login rate limit: per-IP failure counter (`map[string]{count int; until time.Time}` behind a mutex); ≥5 failures → 429 for 60s; success resets. IP from `r.RemoteAddr` host part (no proxy-header trust in v1).

- [ ] **Step 1: Failing tests** (httptest against a real store in t.TempDir; create an admin with `HashPassword`):

Write tests covering: GET /login renders a form containing `name="csrf"`-less login (login form itself needs no CSRF — assert it contains `name="username"`); wrong password → 401 and after 5 tries → 429 even with the right password; correct login → 303/302 with `Set-Cookie` containing `HttpOnly` and `SameSite=Lax`; authenticated request passes Middleware and `SessionFrom` yields the username; unauthenticated page GET → 302 `/login`; POST without csrf → 403; POST with csrf but wrong Origin header → 403; logout deletes the session (subsequent request redirects). ~140 lines; write them out fully.

- [ ] **Step 2: Verify failure → implement → verify pass.** Implementation per the Produces block; token hashing `sha256.Sum256` hex; `SessionFrom(ctx) *store.Session` via unexported context key.

- [ ] **Step 3: Commit**

```bash
git add internal/dash
git commit -m "feat: dashboard auth with sessions, csrf, and login rate limit"
```

---

### Task 6: Dashboard server and read views

**Files:**
- Create: `internal/dash/server.go`, `internal/dash/views.go`, `internal/dash/templates/base.html`, `templates/login.html` (moved/kept), `templates/runs.html`, `templates/run.html`, `templates/findings.html`, `templates/skills.html`, `templates/skill.html`, `templates/config.html`, `templates/audit.html`, `internal/dash/static/style.css`
- Test: `internal/dash/views_test.go`
- Modify: `cmd/agents/main.go` (serve starts the HTTP server)

**Interfaces:**
- Consumes: Tasks 3/5, `sched.Sched` (only in Task 8 for actions — this task takes it as a field but only reads `Paused()`).
- Produces: `dash.New(st *store.Store, dep *config.Deployment, sc *sched.Sched) (*Server, error)`; `(*Server).Handler() http.Handler` (all routes + middleware chain: security headers → auth); `(*Server).ListenAndServe(ctx) error` binding `cfg.Dashboard.Host:Port`, graceful shutdown on ctx done. Security headers on every response: `Content-Security-Policy: default-src 'self'`, `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`.
- Routes (GET): `/` runs list (limit 100: id, group, scope, state chip, started/finished, warnings marker, link); `/runs/{id}` run detail (fields + agent-run table incl. model + notes + error, warnings pre block, findings filed in this run — `ListFindings("", "", 200)` filtered in Go by FirstRunID==id); `/findings` (filters `?status=&agent=` as form selects, table with links to GitHub issues `https://github.com/<repo>/issues/<n>`); `/skills` (agent list with revision counts); `/skills/{agent}` (latest content in `<pre>`, revision table with diffs in `<details>`); `/config` (read-only: pretty-printed config JSON with the token env NAME shown but never any env VALUE); `/audit` (last 200). All templates extend `base.html` (nav + `{{block "content"}}`), no external assets, one small `style.css` served from the embedded FS at `/static/style.css`.

- [ ] **Step 1: Failing tests** — httptest with seeded store: login helper (reuse Task 5 pattern) then assert: `/` contains a seeded run's group and state; `/runs/1` contains agent name and model; `/findings?status=filed` contains the seeded finding title and omits a false_positive one; `/skills/security` contains skill content; `/config` contains `"token_env"` name and does NOT contain a planted env value (set `t.Setenv("AGENTS_TEST_TOKEN", "sekret-value")`, point config at it, assert "sekret-value" absent); every response carries the four security headers. Write fully (~120 lines).

- [ ] **Step 2: Verify failure → implement.** `//go:embed templates static` FS; `template.ParseFS`; handlers thin (store query → struct → ExecuteTemplate); route with Go 1.22 patterns (`GET /runs/{id}` etc.). Keep every template short and semantic; `base.html` nav links all six sections + logout form (POST with csrf hidden input from session).

- [ ] **Step 3: Wire into serve.** `cmd/agents` serve: after BuildEnv, `srv, err := dash.New(...)`; run `srv.ListenAndServe(ctx)` in a goroutine alongside `sched.Start(ctx)`; startup line prints the dashboard URL. Manual check: `agents serve` + browser login works against a scratch deployment.

- [ ] **Step 4: Full suite green, commit**

```bash
git add internal/dash cmd/agents
git commit -m "feat: embedded dashboard views"
```

---

### Task 7: SSE live updates

**Files:**
- Create: `internal/dash/sse.go`, `internal/dash/sse_test.go`
- Modify: `internal/dash/server.go` (route `/events`), `templates/base.html` (client script), `internal/dash/static/live.js`

**Interfaces:**
- Produces: `dash.Watcher` — a goroutine started by `New` that polls the store every 2s computing a change stamp: `(max runs.id, count runs not finished, max agent_runs.id, max agent_runs.finished_at, max findings.updated_at)` via one SQL each; when the stamp differs from the previous, broadcast `event: changed\ndata: {}\n\n` to all subscribers. `GET /events` (auth-required) subscribes: sets `Content-Type: text/event-stream`, `Cache-Control: no-cache`, flushes an initial `: hello\n\n`, forwards broadcasts, sends `: ping\n\n` every 25s, cleans up on client disconnect. `static/live.js` (loaded by base.html): `new EventSource('/events')` → on `changed`, if `document.body.dataset.live === "1"` call `location.reload()`; pages `/`, `/runs/{id}`, `/findings` set `data-live="1"` on `<body>`.
- Poller stops when the server's ctx is done.

- [ ] **Step 1: Failing test** — httptest: subscribe to `/events` with an authenticated client using a request with a cancellable context; read the initial comment; then mutate the store (insert a run); assert a `changed` event arrives within 5s (bufio scan on the response body). Second test: unauthenticated `/events` → 401. Write fully.

- [ ] **Step 2: Verify failure → implement → verify pass.** Broadcast via a `map[chan struct{}]bool` + mutex; non-blocking sends (skip slow subscribers). Poll interval 2s via ticker; use `http.NewResponseController(w).Flush()` after each write.

- [ ] **Step 3: Commit**

```bash
git add internal/dash
git commit -m "feat: sse live updates via store polling"
```

---

### Task 8: Operator actions

**Files:**
- Create: `internal/dash/actions.go`, `internal/dash/actions_test.go`
- Modify: `internal/dash/server.go` (routes), `templates/base.html` + `templates/runs.html` + `templates/findings.html` + `templates/skill.html` (forms/buttons)

**Interfaces:**
- Consumes: `sched.Sched` (Trigger/CancelActive/SetPaused/Paused), store, `scan.Retrospective`-adjacent skill file writing.
- Produces — POST routes, all behind auth + CSRF, all audited with admin username and detail, all redirecting back with `303 See Other`:
  - `/actions/scan` — form fields `group` (must exist in config) and optional `scope` (`diff`/`full`/empty); `sched.Trigger`; `ErrBusy` → flash "a scan is already running" (flash = query param `?msg=` on the redirect, rendered by base template — keep it that simple).
  - `/actions/pause` and `/actions/resume` — `SetPaused(true/false)`.
  - `/actions/cancel` — `CancelActive()`.
  - `/findings/{fp}/status` — form field `status` restricted to `false_positive` or `filed`; `SetFindingStatus(fp, status, "operator")`; unknown fp → 404.
  - `/skills/{agent}/rollback` — form field `revision` (int); `GetSkillRevision` (absent → 404); write its Content to `skills/<agent>/SKILL.md` (MkdirAll); `AddSkillRevision(agent, content, "", "rollback")`; when `cfg.Skills.GitCommit` is set, git add+commit in the deployment dir with the engine identity (`-c user.name=agents -c user.email=agents@noreply.local`, message `agents: roll back <agent> skill to r<revision>`, pathspec-limited `-- <rel>`), commit failure non-fatal (stderr).
- Buttons: runs page header gets Trigger (group select from config), Pause/Resume (conditional on `Paused()`), Cancel; findings rows get a mark-FP / restore form; skill page revisions get a rollback form.

- [ ] **Step 1: Failing tests** — httptest: trigger with valid group audits `scan_trigger` and (with the blocking-runner env from sched tests, or a plain env where the run finishes) creates a run row; trigger with unknown group → 400; pause → `Paused()` true + audit row; findings status change persists and audits (`operator` verdict source); rollback writes the file, adds a `rollback` revision, and a second GET shows the restored content; every action without CSRF → 403. Write fully (~130 lines).

- [ ] **Step 2: Verify failure → implement → verify pass.**

- [ ] **Step 3: Commit**

```bash
git add internal/dash
git commit -m "feat: operator actions with audit trail"
```

---

### Task 9: Docker packaging

**Files:**
- Create: `Dockerfile`, `.dockerignore`, `deploy/compose.yaml`, `deploy/README.md`
- Modify: `README.md` (Docker section)

**Interfaces:**
- Produces: an image that runs `agents serve` against a mounted deployment; compose file demonstrating both repo modes.

- [ ] **Step 1: Write the files**

`Dockerfile`:

```dockerfile
# build
FROM golang:1.25 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o /out/agents ./cmd/agents

# runtime: node base so the opencode/claude CLIs can run
FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && npm install -g opencode-ai @anthropic-ai/claude-code \
 && useradd -m -u 1000 agents
COPY --from=build /out/agents /usr/local/bin/agents
USER agents
WORKDIR /deployment
ENTRYPOINT ["agents"]
CMD ["serve", "--deployment", "/deployment"]
```

`.dockerignore`: `.git`, `.worktrees`, `docs`, `*.sqlite`, `var/`.

`deploy/compose.yaml`:

```yaml
services:
  agents:
    build: ..
    restart: unless-stopped
    environment:
      AGENTS_GITHUB_TOKEN: ${AGENTS_GITHUB_TOKEN:?set in .env}
      # keys for your model providers, e.g. OPENROUTER_API_KEY / ANTHROPIC_API_KEY
    volumes:
      - ./deployment:/deployment            # config.json, agents/, skills/, var/
      # path mode: mount an existing clone and set "repo": {"path": "/repo", "fetch": false}
      # - /home/you/code/your-repo:/repo:ro
    ports:
      - "127.0.0.1:46180:46180"
```

`deploy/README.md`: 25-line walkthrough — build, create deployment dir from `examples/basic`, set `dashboard.host` to `0.0.0.0` inside the container (origin stays the externally visible URL, `cookie_secure` true behind HTTPS), create the first admin (`docker compose run --rm -e AGENTS_ADMIN_PASSWORD agents admin create admin --deployment /deployment`), `docker compose up -d`, browse `http://127.0.0.1:46180`. Note that claude CLI auth in-container comes from `ANTHROPIC_API_KEY`, opencode from its provider env keys.

Root `README.md`: add a short "Run with Docker" section pointing at `deploy/`.

- [ ] **Step 2: Verify** — `docker build .` succeeds (skip if the sandbox lacks Docker: then verify `Dockerfile` with `docker --version` first and note the skip in the commit body). `go test ./...` still green (nothing code-side changed).

- [ ] **Step 3: Commit**

```bash
git add Dockerfile .dockerignore deploy README.md
git commit -m "feat: docker image and compose deployment"
```

---

### Task 10: Serve integration smoke test

**Files:**
- Create: `internal/dash/integration_test.go`

**Interfaces:** consumes everything; produces confidence.

- [ ] **Step 1: Write the test**

`TestServeSmoke` — full in-process loop, no network beyond httptest and 127.0.0.1: build the e2e scan env exactly as `workflow_test.go`'s helper does (fixture origin, fake GitHub, fake runner queued for one scan), plus schedules `{"regular": {"cron": "0 6 * * *", "scope": "full"}}`; create an admin; construct `sched.New(env)` and `dash.New(st, dep, sc)`; serve the handler with `httptest.NewServer`. Then, with a cookie-jar client: login; POST `/actions/scan` (group regular) with CSRF; poll `/` until the run row shows `done` (10s cap); GET `/runs/1` and assert the agent name, the fallback-free model, and a filed finding appear; GET `/findings` shows the finding as `filed`; POST the finding to `false_positive`; GET `/audit` contains `scan_trigger` and the status change. ~150 lines; write it fully, reusing exported test helpers where the package boundary allows (the dash tests live in `package dash` — import cycle warning: the scan-env helper lives in `internal/scan`'s test package and is NOT importable; re-create the minimal env inline here: fixture repo via `exec git` like gitrepo's tests, fake GitHub `httptest` handler ~40 lines, `runner.Fake`).

- [ ] **Step 2: Run it** — `go test ./internal/dash/ -run TestServeSmoke -v` → PASS; full `go test ./...` → PASS; `go vet ./...`, `gofmt -l .` clean.

- [ ] **Step 3: Commit**

```bash
git add internal/dash
git commit -m "test: serve + dashboard integration smoke"
```

---

## Post-plan notes

- Spec §11 retention: session pruning happens on every login (call `PruneSessions()` at the top of the login POST) — fold into Task 5 implementation; run pruning already happens per scan.
- Plan 3 candidates (out of scope here): the issue-implementer workflow port (spec §15 M2), goreleaser + version tagging, dashboard polish.
- Live manual smoke after merge: scratch deployment + real CLIs + `agents serve`, browse the dashboard during a real scan.
