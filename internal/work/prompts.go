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

Every criterion must map to at least one task. Call out migrations,
permissions, money/tax math, or public API changes explicitly when present.`,
		p.instructions, issueBlock(issue), scope, criteriaBlock(criteria), repoContext)
}

func condensePlanPrompt(plan string, maxBytes int) string {
	return fmt.Sprintf(`The plan below is too long for review (%d bytes; limit %d).
Rewrite the SAME plan in at most 120 lines and 8 tasks, keeping every task,
file path, acceptance criterion, migration/permission note, and focused
validation. Do not add or remove scope. Return Markdown only, starting with
"## Plan".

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
- Make the smallest change that satisfies every criterion.
- Follow the repository's existing conventions and add or update tests for
  changed behavior.
- Do not commit, push, or edit files outside this worktree.
- Never run 'git reset', 'git checkout -- .', 'git restore', or 'git stash'.
  Those discard the work this step exists to produce. Leave every change in
  the working tree; the worker commits it.
- Do not run the repository's full test suite or full CI gate suite. The
  worker runs the deployment's validation commands after this step. Run only
  focused checks that directly inform the edit.
- Do not add unrelated refactors, dependencies, or formatting churn.
- When finished, summarize what changed and which commands you ran.`,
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
important; everything else as a suggestion.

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
