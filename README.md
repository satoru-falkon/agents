# agents

[![CI](https://github.com/satoru-falkon/agents/actions/workflows/ci.yml/badge.svg)](https://github.com/satoru-falkon/agents/actions/workflows/ci.yml)

`agents` runs scheduled scans of your repository using a fleet of specialist
AI agents (security, test coverage, and whatever else you configure), each
looking for a different class of problem. Findings are deduplicated and
filed as labeled GitHub issues instead of flooding you with repeats. Closing
an issue as *not planned* teaches the responsible agent not to make that
mistake again, so accuracy improves the longer you run it.

The engine is a single Go binary with no knowledge of any particular product
or codebase — everything domain-specific (config, agent profiles, learned
skill files, validation commands) lives in a **deployment directory** that you
own and edit.

It has two config-selected modes:

| Mode | What it does |
|---|---|
| `scan` | Read-only specialist agents file deduplicated findings as GitHub issues. |
| `work` | Claim a labelled issue, triage it, plan, implement in an isolated worktree, validate, review, and open a draft PR. |

A deployment can enable either or both. See
[docs/plans/2026-12-05-unified-agent-go-work-mode.md](docs/plans/2026-12-05-unified-agent-go-work-mode.md)
for the work-mode design.

## Quickstart

```sh
go install github.com/satoru-falkon/agents/cmd/agents@latest

cp -r examples/basic my-deployment
cd my-deployment
# Edit config.json: set repo.github and repo.clone_url (or repo.path, see
# below) to your repository, and adjust the agents/schedules/models to taste.

export AGENTS_GITHUB_TOKEN=ghp_your_token_with_issues_write

agents validate --deployment .
agents scan --deployment .
```

`agents scan` runs one scan synchronously and exits — good for a first try,
for CI, or for anyone who'd rather drive scheduling from system cron than
the engine's own scheduler (see below).

## Work mode

Enable `modes.work` in `config.json` (see `examples/work-mode/`) to turn
labelled issues into reviewed pull requests:

```sh
agents work --deployment . --once            # process at most one queued issue
agents work --deployment . --issue 42        # process exactly #42
agents work --deployment . --issue 42 --fresh  # discard the job checkpoint and retry #42
agents serve --deployment .                  # poll continuously + dashboard
```

Labels are the queue and the durable state: `queue_label`,
`in_progress_label`, `needs_info_label`, and `blocked_label`. Every stage is
checkpointed in SQLite, so a restarted process resumes where it stopped. The
worker uses the deployment's `validation_commands` and opens draft PRs by
default. `modes.work.models` overrides the model per stage (`triage`,
`planning`, `review`, `implementation`, `retrospective`); stages without an
override use `defaults.model`. `model_fallbacks` tries a second model when the
first is rate-limited. `escalation` picks a stronger planner/reviewer only when
the first plan exceeds configured byte/criteria/file budgets.
`limit_cooldown_minutes` pauses the queue on a provider usage limit instead of
parking every ticket. `plan_max_bytes` (default 32768) and `plan_max_lines`
(default 120) reject or condense an overlong plan before review; a plan that
still breaks the contract is parked. `validation_timeout_minutes` bounds the
whole validation phase, `run_plan_validation` (default true) runs the plan's
focused commands and records each result, and `require_gate_receipt` refuses
to publish unless the repository's gate receipt exists for the shipped HEAD.
`skip_change_review` lets a deployment trade the final model review
for throughput, but security/severity labels, a blocking plan finding, and
review-only decision records always get a change review. The worker commits a
`WIP #<n>` checkpoint at implementation, validation and review boundaries, so
a killed process leaves a branch commit instead of a dirty worktree. The
planner must map every `ACn`, record deviations, and name the test that bites;
publishing ticks each criterion with captured evidence (or marks it
`not verified`), includes the review table, plan-named commands and any scope
changes, and can file deferred findings as `review-follow-up` issues. An optional
`modes.work.retrospective` step reviews a finished or
parked run and files up to `max_issues` evidence-backed improvement issues
(default label `agent-improvement`). The dashboard's **Jobs** tab shows the
active job, its current stage,
scope and acceptance criteria, plan, validation evidence, reviews, timeline,
and PR link; it refreshes live as the worker records transitions.

Keep scan findings and work tickets on separate labels. A scan finding is
filed for review; promoting it to the work queue is a deliberate label change.

## Run with Docker

To run `agents` in a container, see [deploy/README.md](deploy/README.md) for a
quick walkthrough. The image includes the `claude` and `opencode` CLIs so
agents can invoke them — just pass your API keys via environment variables.

## Two ways to point at your repo

The engine needs a local checkout to scan. `config.json`'s `repo` section
supports two modes:

- **Managed clone** (`repo.clone_url`): the engine clones the repository
  itself under `var/repo` inside the deployment directory and keeps it
  up to date by fetching before every scan.
- **Existing checkout** (`repo.path`): point at a clone you manage yourself
  — for example a Docker-mounted volume — and the engine scans it in place
  without ever cloning. Set `"fetch": false` in `repo` if you don't want the
  engine to `git fetch` before each scan (useful when whatever mounts the
  volume already keeps it current).

Either way, each scan checks out a detached, read-only snapshot of the
configured `base_branch` at its current commit, so a scan in progress is
never affected by a concurrent push.

## Running on a schedule

```sh
agents serve --deployment /path/to/my-deployment
```

`agents serve` runs the engine as a long-lived daemon: a built-in scheduler
that fires each `schedules` entry on its `cron` expression — scope `diff`,
to scan only files changed since the group's last successful run, or
`full`, to scan everything — plus the embedded dashboard described below.
It's the easiest way to run `agents` continuously: one process, one thing to
keep alive, nothing else to wire up.

If you'd rather drive scheduling yourself — system cron, systemd timers, a
CI pipeline — `agents scan` does one run and exits, and `schedules[*].cron`
is metadata only (your own scheduler is what actually fires the runs):

```cron
0 6,18 * * * agents scan --deployment /path/to/my-deployment
```

Pass `--group <name>` to pick which schedule's agents and scope to use, and
`--scope` to override the scope for one run.

## Dashboard

`agents serve` also exposes a small, no-JS-framework web UI for watching and
operating the daemon. `config.json`'s `dashboard` section controls it:
`host`/`port` say where it binds (default `127.0.0.1:46180`), and `origin`
is the external URL it tells itself it's reachable at, used for cookie/CSRF
checks — set it to whatever a browser will actually type in, e.g. behind a
reverse proxy.

Create the first login before you connect:

```sh
agents admin create <username> --deployment /path/to/my-deployment
```

then open `dashboard.origin` in a browser, log in, and you'll find:

- **Runs** — the run list and per-run detail, with live progress over SSE
  while a scan is in flight, plus buttons to trigger a scan on demand or
  pause/resume/cancel a schedule group.
- **Findings** — every filed finding and its status, with a button to mark
  it `false_positive` or re-file it as `filed` without leaving the browser.
- **Skills** — each agent's current skill file and its revision history,
  with a rollback action.
- **Config** and **Audit** — a read-only view of the loaded configuration,
  and a log of every operator action taken through the dashboard.

Marking a finding `false_positive` from the dashboard feeds the same
feedback signal as closing its GitHub issue *not planned* — it's still the
learning loop described next: the fingerprint is blocked and the next
scan's retrospective step rewrites the agent's skill file accordingly.

## The feedback loop

Every finding is filed as a GitHub issue carrying a stable fingerprint
(agent + category + file + a model-supplied hint), so the same underlying
problem is never filed twice. What happens next depends on how you close it:

- Close it **not planned** (or label it `false-positive`): the finding is
  marked a false positive, its fingerprint is permanently blocked from being
  refiled, and the next scan's retrospective step rewrites the reporting
  agent's skill file so it learns the class of mistake and avoids it going
  forward.
- Close it **completed**: the finding is marked fixed. If it ever recurs at
  the same fingerprint, the next scan reopens the same issue as a
  regression instead of filing a new one.
- Reopen a closed issue: the finding goes back to being actively tracked.

Skill file rewrites are only committed automatically if you set
`skills.git_commit` to `true`; leave it `false` (the default) unless your
deployment directory is itself a git repository, since the commit will fail
otherwise.

## Design

See [`docs/specs/2026-08-15-scanner-engine-design.md`](docs/specs/2026-08-15-scanner-engine-design.md)
for the full design: architecture, config schema, runner abstraction,
dedup/filing/retrospective algorithms, and the dashboard.
