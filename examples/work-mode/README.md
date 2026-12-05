# Work-mode example

A deployment that implements labelled GitHub issues instead of scanning for
findings.

```sh
cp -r examples/work-mode my-work-deployment
cd my-work-deployment
# edit config.json: repo.github, repo.path, validation_commands, models
export AGENTS_GITHUB_TOKEN=...
agents validate --deployment .
agents work --deployment . --once
```

The `profiles` in this example point at the generic roster in
`internal/work/profiles/` so there is only one copy in the repository. A real
deployment should copy that directory next to `config.json` and point at the
local files, because deployment directories are meant to be standalone and
must not be pushed to this repository.

What happens to a queued issue:

1. triage with `product-manager` (scope + acceptance criteria, or a
   `needs-human` park with questions);
2. plan, reviewed by the `plan_review` profiles;
3. risk review by matching `risk_review` profiles;
4. implementation in an isolated worktree;
5. `validation_commands` (with one repair attempt);
6. change review against every criterion;
7. commit, push, and a draft PR that `Resolves #N`.

Labels are the durable state: `queue_label`, `in_progress_label`,
`needs_info_label`, and `blocked_label`. The SQLite job checkpoint lets a
restarted process resume the last completed stage.

Do not enable `scan` agents and `work` mode against the same issue queue unless
you intend both to act on it; scanner findings are filed with their own label
(`github.issue_labels`) and are not promoted to the work queue automatically.
