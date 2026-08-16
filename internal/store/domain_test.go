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

func TestMarkInterruptedFailsStrayAgentRuns(t *testing.T) {
	s := openTest(t)
	run, _ := s.CreateRun("regular", "full")
	ar, err := s.CreateAgentRun(run, "security", "planned-model")
	if err != nil {
		t.Fatal(err)
	}
	n, err := s.MarkInterrupted()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("n = %d, want 1 (agent_runs must not be counted in the return value)", n)
	}
	var state, errMsg string
	if err := s.DB.QueryRow(`SELECT state, error FROM agent_runs WHERE id = ?`, ar).Scan(&state, &errMsg); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || errMsg != "interrupted" {
		t.Fatalf("agent_run after MarkInterrupted = state=%q error=%q, want failed/interrupted", state, errMsg)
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
