# agents — scheduled multi-specialist repository scanner

Status: approved design, pre-implementation
Date: 2026-08-15

## 1. Overview

`agents` is a self-hosted engine that runs scheduled scans of a git repository
using a configurable fleet of specialist AI agents (security, performance,
test coverage, domain experts, …), files deduplicated findings as GitHub
issues, and improves its own accuracy over time by learning from
false-positive verdicts.

The engine is a single Go binary. Everything domain- or repo-specific lives in
a **deployment directory** owned by the user: configuration, agent profiles,
and skill files. The engine repository contains no knowledge of any particular
product or codebase.

### Goals

- Twice-daily (configurable) scans by parallel specialist agents.
- Findings filed automatically as labeled GitHub issues, with stable
  fingerprints so the same finding is never filed twice.
- A feedback loop: closing an issue as *not planned* (or labeling it
  `false-positive`) marks the finding as a false positive, permanently blocks
  its fingerprint, and feeds a retrospective step that rewrites the agent's
  skill file so the *class* of mistake is avoided next run.
- Pluggable model runners: `opencode` and `claude` CLIs as subprocesses, model
  chosen per agent.
- An embedded operations dashboard (auth, live progress, findings browser,
  skill revision history).
- Single static binary, SQLite persistence, no external services beyond
  GitHub and the model CLIs.

### Non-goals (v1)

- Implementing fixes. The scanner only reads and reports. An
  issue-implementing workflow is a possible milestone 2 on the same engine.
- Multiple repositories per process. One deployment directory per process;
  run several processes for several repositories.
- Any hosted/SaaS mode. This is a self-hosted operator tool.

## 2. Architecture

```text
                 ┌──────────────────────────────────────────┐
                 │ agents (single Go binary)                │
 Browser ── HTTP │  ├── dashboard (embedded UI, SSE)        │
                 │  ├── scheduler (cron)                    │
                 │  ├── scan workflow engine                │
                 │  ├── github sync poller                  │
                 │  ├── runner adapters (opencode | claude) │
                 │  └── SQLite (WAL)                        │
                 └───────┬──────────────────┬───────────────┘
                         │                  │
                deployment directory   managed repo clone
                (config, agents/,      (read-only detached
                 skills/, var/)         snapshots per scan)
```

The engine never runs agents inside a user's working checkout. It maintains
its own clone of the target repository and creates a detached read-only
worktree snapshot of `origin/<base>` for each scan.

## 3. Deployment directory contract

```text
my-deployment/
├── config.json          # everything configurable
├── agents/
│   ├── security.md      # specialist profile: the agent's prompt body
│   └── test-coverage.md
├── skills/
│   ├── security/SKILL.md        # learned knowledge, engine-maintained
│   └── test-coverage/SKILL.md
└── var/
    ├── agents.sqlite    # engine state
    └── repo/            # managed clone of the target repository
```

If the deployment directory is itself a git repository and
`skills.git_commit` is enabled, the engine commits each skill revision there,
giving skill evolution a full audit history.

### config.json

```jsonc
{
  "repo": {
    "github": "acme/webapp",          // owner/name used for issues
    "clone_url": "https://github.com/acme/webapp.git",
    "base_branch": "main"
  },
  "github": {
    "token_env": "AGENTS_GITHUB_TOKEN",
    "issue_labels": ["agent-scan"],   // always applied, plus agent:<n>, severity:<s>
    "sync_interval_minutes": 15
  },
  "runners": {
    "opencode": { "command": "opencode" },
    "claude":   { "command": "claude" }
  },
  "defaults": {
    "runner": "opencode",
    "model": "openrouter/some-model",
    "timeout_minutes": 20
  },
  "triage": {                          // dedup + retrospective steps
    "runner": "opencode",
    "model": "openrouter/stronger-model"
  },
  "agents": [
    { "name": "security",      "profile": "agents/security.md",
      "model": "openrouter/some-model", "schedule_group": "regular" },
    { "name": "test-coverage", "profile": "agents/test-coverage.md",
      "schedule_group": "regular" }
  ],
  "schedules": {
    "regular": { "cron": "0 6,18 * * *", "scope": "diff" },
    "weekly":  { "cron": "0 3 * * 0",    "scope": "full" }
  },
  "scan": {
    "max_parallel_agents": 3,
    "max_findings_per_agent_per_run": 10
  },
  "skills": { "git_commit": true, "max_bytes": 32768 },
  "dashboard": {
    "host": "127.0.0.1", "port": 46180,
    "origin": "http://127.0.0.1:46180",
    "session_ttl_hours": 24,
    "cookie_secure": false             // must be true when origin is https
  },
  "retention": { "finished_run_days": 60 }
}
```

`agents validate --deployment <dir>` lints the config: unknown keys, missing
profile files, cron syntax, label collisions, unset token env var.

## 4. CLI

```text
agents serve    --deployment <dir>            # scheduler + dashboard daemon
agents scan     --deployment <dir> [--group regular|weekly] [--agent name] [--scope diff|full]
agents validate --deployment <dir>
agents admin create <username> --deployment <dir>   # password via env or prompt
agents version
```

`scan` runs one scan synchronously and exits (useful for testing and for
users who prefer system cron over the built-in scheduler).

## 5. Runner abstraction

```go
type RunRequest struct {
    Prompt      string        // full prompt, includes output-format contract
    Model       string
    WorkDir     string        // read-only repo snapshot
    Timeout     time.Duration
}

type RunResult struct {
    RawOutput string
    Model     string          // model that actually answered (attribution)
}

type Runner interface {
    Run(ctx context.Context, req RunRequest) (RunResult, error)
}
```

Two adapters in v1, both `os/exec` subprocesses in `WorkDir`:

- **opencode**: `opencode run --model <model> <prompt>` (exact flags pinned
  during implementation against the installed version; adapter owns the
  mapping).
- **claude**: `claude -p --model <model> --output-format json` with the
  prompt on stdin.

Structured output contract: every prompt instructs the model to emit its JSON
result between `BEGIN_AGENTS_JSON` / `END_AGENTS_JSON` markers. The engine
extracts the block, parses, and validates against the findings schema. On
parse/validation failure it re-asks once with the error appended; a second
failure marks that agent run failed without failing the whole scan.

Agents are instructed that the snapshot is read-only and they must not modify
files; the snapshot is discarded after the scan regardless, so a misbehaving
model cannot corrupt anything durable.

## 6. Scan workflow

States: `pending → recon → scanning → deduping → filing → retrospective →
done | partial | failed`. One scan runs at a time per process; the scheduler
skips a tick if a scan is active (recorded as `skipped` in the runs table).

1. **recon** — `git fetch`; create detached worktree at `origin/<base>`;
   compute scope. `diff` scope = files changed between the last successful
   run's commit and HEAD (`git diff --name-only`); first run or `full` scope
   = entire tree. Record commit SHA on the run.
2. **scanning** — run enabled agents for the schedule group with bounded
   concurrency (`max_parallel_agents`). Each prompt is assembled from:
   - the agent profile (`agents/<name>.md`),
   - the agent's skill file (`skills/<name>/SKILL.md`, if present),
   - the scope (file list + instruction to ground findings in it, while
     free to read any file for context),
   - the findings JSON schema and output contract,
   - a `notes` field request: dead-end searches and observations for the
     retrospective.
3. **deduping** — see §7.
4. **filing** — create GitHub issues for surviving findings (§8).
5. **retrospective** — see §9. Failure here degrades the run to `partial`,
   never `failed`.

Every state transition, agent start/finish, and error is persisted and
streamed to the dashboard via SSE.

### Findings schema (per agent run)

```jsonc
{
  "findings": [
    {
      "title": "SQL built by string concatenation in export handler",
      "severity": "high",              // critical | high | medium | low
      "category": "sql-injection",     // agent-defined, stable, kebab-case
      "files": [ { "path": "server/export.go", "line": 118 } ],
      "evidence": "…exact code and why it is a problem…",
      "recommendation": "…what to change…",
      "fingerprint_hint": "export handler builds SQL with fmt.Sprintf"
    }
  ],
  "notes": "searched for X, ruled out Y because Z"
}
```

## 7. Fingerprints and deduplication

`fingerprint = sha256(agent • category • primary file path • normalized
fingerprint_hint)` where normalization lowercases, collapses whitespace, and
strips volatile tokens (line numbers, hashes). Line numbers are deliberately
excluded so code drift does not resurrect known findings.

Pipeline per new finding:

1. **Exact match** against the `findings` table (all statuses). Match →
   update `last_seen_run`; by default do not file. Two exceptions:
   a `false_positive` match is a hard block forever, independent of skill
   content; a `fixed` match is a **regression** — the engine reopens the
   original issue (or files a new one linking it if reopening fails) and
   sets the status back to `filed`.
2. **Near-duplicate pass** — one triage-model call per scan comparing the
   remaining candidates against open agent-filed issues (title, category,
   fingerprint list from the DB). Judged duplicates are linked to the
   existing finding and not filed.
3. Survivors proceed to filing.

## 8. GitHub integration

A thin internal REST client (stdlib `net/http`, token from the configured env
var). No GitHub SDK dependency. Used endpoints: create issue, list/search
issues, get issue, create label, list labels.

Filing: ensure labels exist (`agent-scan`, `agent:<name>`,
`severity:<sev>`), create the issue with evidence, files, recommendation,
runner/model attribution, and the fingerprint embedded as
`<!-- agents-fingerprint: <hex> -->` so issues stay matchable if retitled.

**Sync poller** (every `sync_interval_minutes`, plus once at startup): list
agent-labeled issues updated since the stored watermark.

- closed with reason `completed` → finding status `fixed` (positive signal)
- closed with reason `not_planned`, or labeled `false-positive` →
  status `false_positive`, fingerprint hard-blocked, queued for the next
  retrospective
- reopened → status `filed` again

Manual status overrides in the dashboard write the same fields, so operator
and GitHub verdicts are interchangeable.

## 9. Retrospective and skills (the learning loop)

Runs at the end of each scan and additionally whenever the sync poller
delivers new false-positive verdicts (batched into the next scheduled scan's
retrospective, or triggerable manually from the dashboard).

Input per agent: its profile, current skill file, this run's stats and notes,
and all false positives verdicts since the last retrospective (with their
original evidence). Output: a complete replacement `SKILL.md`, produced by
the triage model with explicit instructions to *accumulate* knowledge —
repo-specific facts, paths to skip, categories of non-issues, phrasing that
made findings actionable — and to stay under `skills.max_bytes`.

The engine writes the file, records a revision (with unified diff) in
`skill_revisions`, and git-commits when enabled. The dashboard can roll back
to any revision. The skill file is user-editable by hand at any time; the
next retrospective builds on whatever is there.

Two layers of learning, deliberately separate:
- the **fingerprint hard-block** guarantees an exact false positive never
  returns;
- the **skill file** generalizes the reason, suppressing the false
  positive's cousins.

## 10. Dashboard

Embedded via `go:embed` (templates + static assets, no CDN, restrictive CSP,
frame denial). Stdlib `net/http`.

- **Auth**: admin accounts with Argon2id hashes (`x/crypto/argon2`);
  random session tokens stored hashed; `HttpOnly` + `SameSite=Lax` cookies
  (`Secure` per config); CSRF token on mutations; per-IP login rate limit.
- **Live updates**: SSE with 5-second polling fallback.
- **Views**: run timeline; run detail (per-agent live status, durations,
  errors, raw output tail); findings browser (filter by agent/severity/
  status, manual false-positive toggle, links to issues); skills (revision
  history, diffs, rollback); config (read-only render); audit log.
- **Actions**: trigger scan (group/scope), pause/resume scheduler, cancel
  running scan, mark finding false-positive/valid, roll back skill revision.
  All actions audited.

## 11. Data model (SQLite, WAL)

- `runs` — id, group, scope, commit SHA, state, started/finished, error
- `agent_runs` — run id, agent, state, model used, durations, findings
  count, notes, error, raw output (truncated)
- `findings` — fingerprint (unique), agent, category, title, severity,
  files JSON, evidence, recommendation, status
  (`pending_file | filed | fixed | false_positive | duplicate | suppressed`),
  issue number, first/last seen run ids, verdict source (github | operator)
- `skill_revisions` — agent, revision no, content, diff, trigger
  (retrospective | rollback | manual), created at
- `admins`, `sessions`, `audit_log`
- `kv` — sync watermark, schema version, scheduler pause flag

Migrations: embedded ordered SQL files applied at startup inside a
transaction, version tracked in `kv`.

Retention: finished runs and their `agent_runs` older than
`retention.finished_run_days` are pruned. `findings` and `skill_revisions`
are never pruned — they are the memory that dedup and learning depend on.

## 12. Error handling

- Agent failure (timeout, bad output twice, nonzero exit) → agent run
  `failed`, scan continues, run finishes `partial`.
- GitHub filing failure → finding stays `pending_file`; retried next run.
- Sync poller failures are logged and retried next interval; the watermark
  only advances after a fully processed page.
- Scheduler skips ticks while a scan is active; skips are visible in the UI.
- The process is crash-safe: on startup, any run left in an active state is
  marked `failed` with reason `interrupted`.

## 13. Testing

- Unit: fingerprint normalization, config validation, state transitions,
  scope computation (against fixture git repos created in tests), migration
  runner, GitHub client against `httptest` servers, output-marker extraction.
- A `fake` runner adapter (returns canned findings) enables a full end-to-end
  scan test: fixture repo → scan → SQLite assertions → issue payloads
  captured by a fake GitHub server → false-positive verdict → retrospective
  rewrites skill → second scan does not re-file.
- Dashboard handler tests for auth, CSRF, and the mutation endpoints.

## 14. Tech choices

- Go ≥ 1.23, module `github.com/satoru-falkon/agents`
- `modernc.org/sqlite` (pure Go — keeps the binary CGO-free and static)
- `robfig/cron/v3` for schedules
- `golang.org/x/crypto/argon2` for password hashing
- stdlib for HTTP server, templates, GitHub REST client
- Releases: `goreleaser` (multi-platform binaries) + a minimal Dockerfile;
  set up when the first tag ships, not in v1 code.

## 15. Milestones

- **M1 (this spec)**: scanner engine, both runner adapters, dashboard,
  learning loop, example deployment in `examples/` pointed at a public
  fixture repo, README quickstart.
- **M2 (future, separate spec)**: issue-implementer workflow (triage → plan
  → specialist review council → implement in isolated worktree → PR) as a
  second workflow type on the same engine, deployment-configurable.
