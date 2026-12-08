package work

import (
	"fmt"
	"strings"

	"github.com/satoru-falkon/agents/internal/github"
	"github.com/satoru-falkon/agents/internal/runner"
)

const outputContract = `Return the JSON object between the markers, with no prose outside them:
` + runner.JSONBegin + `
{ ... }
` + runner.JSONEnd

func issueBlock(issue github.Issue) string {
	return fmt.Sprintf("<issue number=\"%d\">\n<title>%s</title>\n<body>\n%s\n</body>\n</issue>",
		issue.Number, issue.Title, issue.Body)
}

func criteriaBlock(criteria []string) string {
	var b strings.Builder
	b.WriteString("<acceptance_criteria>\n")
	for i, c := range criteria {
		fmt.Fprintf(&b, "<criterion id=\"AC%d\">%s</criterion>\n", i+1, c)
	}
	b.WriteString("</acceptance_criteria>")
	return b.String()
}

func triagePrompt(p profile, issue github.Issue, repoContext string) string {
	return fmt.Sprintf(`%s

You are triaging one issue before any code is written. Decide whether the
issue has one observable outcome, an identifiable actor or surface, clear
scope boundaries, and acceptance criteria that a reviewer can verify from the
diff and tests. Use the repository context to avoid asking for facts the code
already answers. Do not invent product decisions: if different human answers
would change the behavior, park the issue for those answers.

%s

%s

<repository_context>
%s
</repository_context>

%s

The object must be:
{"outcome":"ready|needs_info|split","scope":"one paragraph","acceptance_criteria":["objective, verifiable criterion"],"questions":["only for needs_info/split"]}

"ready" requires a non-empty scope and at least one acceptance criterion.
"needs_info" means a human must answer the questions before planning.
"split" means the issue contains independently deliverable outcomes; list them
as questions.`,
		p.instructions, issueBlock(issue), criteriaBlock(nil), repoContext, outputContract)
}

func planningPrompt(p profile, issue github.Issue, scope string, criteria []string, repoContext string) string {
	return fmt.Sprintf(`%s

Write an implementation plan for the issue below. Inspect the repository
read-only: do not edit, create, or delete files. Prefer existing services,
models, components, and helpers; name them with a path. The plan must be the
smallest change that satisfies every acceptance criterion.

%s

Scope:
%s

%s

<repository_context>
%s
</repository_context>

Keep the plan under 120 lines and at most 8 tasks; this is a small change, not
a design document. Return Markdown only, starting with "## Plan". Use one
section per task:

### Task T1: <outcome sentence>
Files: <comma-separated paths>
Focused validation: <the cheapest test or command that proves this task>

Every criterion must map to at least one task, and the plan must cite its ID
(e.g. "AC1") in that task. Before returning, include this checklist:

- For every criterion, name the test that must fail before the change and pass
  after it, and the exact assertion that fails. A mutation/bite check names the
  code line, test id, and exact expected failure; if the test's fixture cannot
  reach the mutated line, redesign it instead of claiming a bite.
- For any write rerouted through a shared service, state the transaction or
  savepoint boundary, and show why a refusal at every call site leaves no
  partial row.
- Name the repository's full validation command and the expected runtime. Do
  not plan a full suite or a mutant sweep when a scoped command proves the
  task; escalate only when a scoped mutant survives.
- Resolve mutation preflights before review: a temporary revert or "raise" must
  make the named test fail. If that cannot be demonstrated in planning, write
  the check as a hypothesis to verify, never as an expected failure.
- If a step cannot meet a criterion literally, write a line beginning
  "Deviation: ACn" with the literal constraint and the proposed alternative.
  Never say "met as written" while describing a workaround.
- Keep task-to-AC scope tight. Anything outside the issue's declared scope is
  a separate follow-up, not a task.
- If the change corrects a permission or product rule, sweep every document
  that ships the old wording (specs, decisions, feature docs) and name the
  files in the plan; correcting only the record is not a sweep.

Call out migrations, permissions, money/tax math, or public API changes
explicitly when present. Do not paste whole classes or functions; cite
"path:line" and quote at most a few lines.`,
		p.instructions, issueBlock(issue), scope, criteriaBlock(criteria), repoContext)
}

func condensePlanPrompt(plan string, maxBytes int) string {
	return fmt.Sprintf(`The plan below is too long for review (%d bytes; limit %d).
Rewrite the SAME plan in at most 120 lines and 8 tasks, keeping every task,
file path, acceptance criterion (cite ACn), migration/permission/deviation
note, and focused validation. Do not add or remove scope. Cite file:line
instead of pasting code. Return Markdown only, starting with "## Plan".

<plan>
%s
</plan>`, len(plan), maxBytes, plan)
}

func planReviewPrompt(p profile, issue github.Issue, criteria []string, plan string) string {
	return fmt.Sprintf(`%s

Review the plan below against the issue and acceptance criteria. Identify
correctness, completeness, feasibility, safety, regression, and scope problems.
Classify security, data loss, unsafe behavior, and major correctness defects
as blocking; unmet criteria, failed validation, and functional gaps as
important; everything else as a suggestion. Only report what the plan itself
or the issue evidences.

%s

%s

<plan>
%s
</plan>

%s

The object must be:
{"blocking":[{"summary":"...","details":"...","location":"optional","recommendation":"..."}],"important":[],"suggestions":[]}`,
		p.instructions, issueBlock(issue), criteriaBlock(criteria), plan, outputContract)
}

func riskReviewPrompt(p profile, issue github.Issue, criteria []string, plan string) string {
	return fmt.Sprintf(`%s

Review the plan for risks in your specialist area before implementation.
Report only risks supported by the issue or plan.

%s

%s

<plan>
%s
</plan>

%s

The object must be:
{"blocking":[{"summary":"...","details":"...","location":"optional","recommendation":"..."}],"important":[],"suggestions":[]}`,
		p.instructions, issueBlock(issue), criteriaBlock(criteria), plan, outputContract)
}

func implementationPrompt(issue github.Issue, criteria []string, plan string) string {
	return fmt.Sprintf(`Implement the approved plan in this worktree.

%s

%s

<plan>
%s
</plan>

Rules:
- Make the smallest change that satisfies every criterion and stays inside the
  plan's file list. If a reviewer-requested fix grows the scope, record the
  added file and why in your final summary; do not silently expand it.
- Follow the repository's existing conventions and add or update tests for
  changed behavior.
- Write durable artifacts first: for a review or evidence ticket, create the
  decision/evidence file before the long checks, then append each verdict and
  its exact command/output as it is produced. Do not save the whole deliverable
  for the last task.
- Do not commit, push, or edit files outside this worktree. Do not run
  'git reset', 'git checkout -- .', 'git restore', or 'git stash'. Those
  discard the work this step exists to produce. Leave every change in the
  working tree; the worker commits a checkpoint at phase boundaries.
- Do not run the repository's full test suite or full CI gate suite. The
  worker runs the deployment's validation commands after this step. Run only
  focused checks that directly inform the edit, with a bounded timeout.
- When a focused check fails in a test outside this ticket's diff, do not
  debug it here: note the failing test and its output, and let the worker park
  or file it. Never iterate for hours on an out-of-scope red test.
- A test may not patch configuration the exercised path never reads. For a
  deletion or guard fix, record the red observation before the fix (the row or
  branch that existed) and the positive control after it.
- When finished, summarize what changed, which commands you ran, and any
  criterion you could not verify.`,
		issueBlock(issue), criteriaBlock(criteria), plan)
}

func implementationRepairPrompt(issue github.Issue, criteria []string, plan, evidence string) string {
	return fmt.Sprintf(`%s

The previous implementation did not pass review or validation. Repair it in
this worktree, keeping the approved plan. Do not commit or push.

%s

<plan>
%s
</plan>

<failure>
%s
</failure>

Fix the underlying cause, not the symptom. Re-run the focused test or command
that exposed the failure and summarize what changed. Never run 'git reset',
'git checkout -- .', 'git restore', or 'git stash': keep the existing changes
and repair them in place.`,
		issueBlock(issue), criteriaBlock(criteria), plan, evidence)
}

func changeReviewPrompt(p profile, issue github.Issue, criteria []string, plan, diff, validation string) string {
	return fmt.Sprintf(`%s

Review the implementation diff below. Reconcile every acceptance criterion and
every plan task with concrete diff or test evidence. Classify security, data
loss, unsafe behavior, and major correctness defects as blocking; unmet
criteria, failed validation, functional defects, and incomplete work as
important; everything else as a suggestion. A mutation or "test bites" claim
only counts when the verdict says the mutant was executed; reading an assertion
is "not demonstrated", never "resolves".

%s

%s

<plan>
%s
</plan>

<validation>
%s
</validation>

<diff>
%s
</diff>

%s

The object must be:
{"blocking":[{"summary":"...","details":"...","location":"optional","recommendation":"..."}],"important":[],"suggestions":[]}`,
		p.instructions, issueBlock(issue), criteriaBlock(criteria), plan, validation, diff, outputContract)
}

func evidencePrompt(issue github.Issue, criteria []string, plan string, validation []ValidationCheck, diff string) string {
	var checks strings.Builder
	for _, check := range validation {
		fmt.Fprintf(&checks, "<command status=%q>%s\n%s\n</command>\n", check.Status, check.Command, tail(check.Evidence, 12000))
	}
	return fmt.Sprintf(`You are auditing one finished implementation against its acceptance criteria.
For each criterion, decide what the run actually demonstrated. Use only the
validation output, the diff, and the plan. A passing wrapper command proves the
wrapper passed, not that a criterion asking for a different command, a count of
runs, or a mutation was executed.

%s

%s

<plan>
%s
</plan>

<validation>
%s
</validation>

<diff>
%s
</diff>

%s

The object must be:
{"criteria":[{"id":"AC1","status":"verified|partial|unverified","evidence":"what was observed, naming the command/test and result","command":"optional exact command"}]}

"verified" means the run produced direct evidence for the whole criterion.
"partial" means some but not all of it was demonstrated. "unverified" means the
run did not demonstrate it; say so plainly instead of inferring from the plan.`,
		issueBlock(issue), criteriaBlock(criteria), plan, checks.String(), diff, outputContract)
}
