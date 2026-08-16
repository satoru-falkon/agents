package scan

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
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

	dec, warns, err := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if err != nil {
		t.Fatal(err)
	}
	if len(dec) != 1 || dec[0].Action != "skip" {
		t.Fatalf("decisions = %+v", dec)
	}
	if len(warns) != 0 {
		t.Fatalf("warns = %v", warns)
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

	dec, warns, _ := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if dec[0].Action != "skip" {
		t.Fatalf("false positive re-surfaced: %+v", dec[0])
	}
	if len(warns) != 0 {
		t.Fatalf("warns = %v", warns)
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

	dec, warns, _ := Dedup(context.Background(), s, allNewTriage(0), "m", run, "security", []Finding{f})
	if dec[0].Action != "regression" || dec[0].IssueNumber != 15 {
		t.Fatalf("regression not detected: %+v", dec[0])
	}
	if len(warns) != 0 {
		t.Fatalf("warns = %v", warns)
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

	dec, warns, err := Dedup(context.Background(), s, triage, "m", run, "security", []Finding{fresh})
	if err != nil {
		t.Fatal(err)
	}
	if dec[0].Action != "skip" {
		t.Fatalf("near-dup not skipped: %+v", dec[0])
	}
	if dec[0].IssueNumber != 30 {
		t.Fatalf("decision IssueNumber not set to duplicate target: %+v", dec[0])
	}
	if len(warns) != 0 {
		t.Fatalf("warns = %v", warns)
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
	// An existing open finding so the candidate isn't dismissed before ever
	// reaching triage (Dedup short-circuits nearDuplicates when there's
	// nothing open to compare against).
	old := mkFinding("old title", "old hint")
	oldFP := fingerprint.Compute("security", old.Category, old.Files[0].Path, old.FingerprintHint)
	s.InsertFinding(&store.Finding{Fingerprint: oldFP, Agent: "security", Category: old.Category,
		Title: old.Title, Severity: old.Severity, FilesJSON: "[]", Evidence: "e", Recommendation: "r"}, run)
	s.SetFindingIssue(oldFP, 30)

	triage := &runner.Fake{Queue: []string{"no markers, model rambled"}}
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
