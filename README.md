# agents

`agents` runs scheduled scans of your repository using a fleet of specialist
AI agents (security, test coverage, and whatever else you configure), each
looking for a different class of problem. Findings are deduplicated and
filed as labeled GitHub issues instead of flooding you with repeats. Closing
an issue as *not planned* teaches the responsible agent not to make that
mistake again, so accuracy improves the longer you run it.

The engine is a single Go binary with no knowledge of any particular product
or codebase — everything domain-specific (config, agent profiles, learned
skill files) lives in a **deployment directory** that you own and edit.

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

`agents scan` does one run and exits, so pair it with your own scheduler —
cron, systemd timers, a CI pipeline — however you already run periodic jobs:

```cron
0 6,18 * * * agents scan --deployment /path/to/my-deployment
```

`config.json`'s `schedules` map is metadata for this: each entry names a
`cron` expression (informational — nothing in the engine reads it yet) and a
`scope` (`diff`, to scan only files changed since the group's last
successful run, or `full`, to scan everything). Pass `--group <name>` to
pick which schedule's agents and scope to use, and `--scope` to override the
scope for one run.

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
dedup/filing/retrospective algorithms, and the dashboard planned for a later
release.
