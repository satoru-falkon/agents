# Unified agent: Go work mode

Status: implemented v1 (2026-12-05)
Branch: `feat/go-work-mode`

## Goal

One Go binary, one deployment directory, two config-selected modes:

- `scan` — today's read-only specialist scanners that file findings.
- `work` — an issue worker that turns a labelled GitHub issue into a branch,
  an implementation, validation evidence, and a draft pull request.

Both modes share the repo access, runner/model abstraction, SQLite store,
GitHub client, profiles, and dashboard. A deployment enables either or both.

```jsonc
"modes": {
  "work": {
    "enabled": true,
    "queue_label": "agent:ready",
    "in_progress_label": "agent:in-progress",
    "needs_info_label": "agent:needs-human",
    "blocked_label": "agent:blocked",
    "poll_minutes": 5,
    "branch_prefix": "agent/issue-",
    "worktree_dir": "var/worktrees",
    "validation_commands": ["make check"],
    "attribution": "the agents issue worker",
    "profiles": [
      { "id": "product-manager", "file": "agents/work/product-manager.md", "phases": ["triage"] },
      { "id": "software-architect", "file": "agents/work/software-architect.md", "phases": ["plan_review"] },
      { "id": "qa", "file": "agents/work/qa.md", "phases": ["plan_review"] },
      { "id": "security", "file": "agents/work/security.md", "phases": ["risk_review"], "when": ["(?i)\\bauth", "(?i)\\brls\\b"] }
    ],
    "draft_pr": true
  }
}
```

## Workflow

```
queued -> triaging -> planning -> plan_review -> implementing
       -> validating -> change_review -> pr_open -> done
                         |                |
                         +-> blocked      +-> needs_info
```

Every transition is stored as a job checkpoint in SQLite, so a restarted
process resumes at the last completed step instead of redoing work.

1. **Claim** — list open issues carrying `queue_label`, skip any carrying an
   in-progress/blocked/needs-human label, take the oldest, add
   `in_progress_label`.
2. **Triage** — one model call with the triage profile. Produces scope and
   objective acceptance criteria. If a product decision is missing, comment the
   questions, park as `needs_info`, and stop.
3. **Plan** — read-only model call in the worktree. Produces a Markdown plan
   with `### Task T1:` sections and the files it expects to touch.
4. **Plan review** — profiles whose `phases` include `plan_review`; optional
   `when` regexes select conditional reviewers from title/body/criteria/plan.
   Blocking or important findings send the plan back once.
5. **Risk review** — profiles with `phases: ["risk_review"]` matching `when`.
   v1 treats blocking/important findings like plan-review findings: the plan is
   revised once and implementation continues. A human `risk_approval` park is
   deferred until the Jobs dashboard can approve it.
6. **Implement** — editing model call in an isolated worktree created from
   `repo.base_branch`. The worktree must be dirty afterwards.
7. **Validate** — run each `validation_commands` entry in the worktree. A
   failure gets one repair attempt with the failure output; a second failure
   parks as `blocked`.
8. **Change review** — review the diff against the acceptance criteria and
   plan. Blocking findings get one repair attempt.
9. **Publish** — commit, push the branch, open a draft PR whose body lists
   criteria, plan tasks, validation commands, and model attribution, then
   comment the PR URL and remove the in-progress label.

Failure handling is explicit: every handled error adds an issue comment with
the failing stage and evidence, then parks the job (`blocked`) instead of
leaving it claimed forever.

## Store

`0004_work_jobs.sql`:

- `jobs(issue_number, state, branch, worktree, pr_url, checkpoint, error,
  attempts, created_at, updated_at, finished_at)`
- `job_events(id, issue_number, state, detail, created_at)`

`checkpoint` is JSON: `scope`, `acceptance_criteria`, `plan`, `base_sha`,
`commit_sha`, `reviews`, `validation`, `model_attribution`.

## Prompts and profiles

Prompt text is product-neutral:

- triage: one observable outcome, actor, scope boundary, acceptance criteria,
  and unanswered product decisions;
- planning: tasks with file paths and focused tests;
- plan/risk review: blocking / important / suggestions, attributed to a
  profile;
- implementation: follow the plan, no unrelated changes;
- change review: reconcile every criterion and plan task with evidence.

Profiles are deployment files. The repository ships a small generic roster
under `internal/work/profiles/` so a new deployment works without authoring
prompts first. Repo names, labels, commands, models, and domain specialists
belong in the deployment directory, never in this repository.

## Modes and scheduling

- `agents scan --group <g>` — existing behaviour, unchanged.
- `agents work --once`, `agents work --issue N` — one poll or one issue.
- `agents serve` — starts the scanner scheduler (if scan agents exist) and the
  work poll loop (if work mode is enabled) against the same dashboard/state.

`validate` rejects a deployment that enables neither mode, and work-mode
deployments must have at least one triage profile and one validation command.

## Retrospective

`modes.work.retrospective` is optional. After a job reaches `done` or
`blocked`, the worker sends the issue, scope, criteria, plan, validation,
reviews, and transition timeline to the review model and asks for a small
JSON set of improvement issues. Each issue is filed with the configured label
(default `agent-improvement`), deduplicated by open title, capped by
`max_issues`, and recorded in the job checkpoint. A clean run files nothing.

## Deferred

- Full dashboard Jobs controls (v1 has a live Jobs list and a detail page with
  stage, criteria, plan, validation, reviews, timeline, and PR; approve/retry/
  abandon actions are not wired yet).
- Multiple concurrent issues: v1 processes one issue at a time.
- Risk approval UI: v1 parks and requires an operator comment; dashboard
  approval follows.
- Repair loops beyond one attempt per stage.
