package scan

import (
	"strings"
	"testing"
)

const validReport = `{
  "findings": [{
    "title": "SQL concatenation in export",
    "severity": "high",
    "category": "sql-injection",
    "files": [{"path": "server/export.go", "line": 118}],
    "evidence": "fmt.Sprintf builds the query",
    "recommendation": "use parameters",
    "fingerprint_hint": "export handler builds sql"
  }],
  "notes": "checked auth paths, clean"
}`

func TestParseReportValid(t *testing.T) {
	r, err := ParseReport([]byte(validReport))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Findings) != 1 || r.Findings[0].Severity != "high" || r.Notes == "" {
		t.Fatalf("bad parse: %+v", r)
	}
}

func TestParseReportRejects(t *testing.T) {
	bad := []string{
		strings.Replace(validReport, `"high"`, `"catastrophic"`, 1),            // bad severity
		strings.Replace(validReport, `"sql-injection"`, `""`, 1),               // empty category
		strings.Replace(validReport, `"server/export.go"`, `""`, 1),            // empty path
		strings.Replace(validReport, `"SQL concatenation in export"`, `""`, 1), // empty title
	}
	for i, b := range bad {
		if _, err := ParseReport([]byte(b)); err == nil {
			t.Errorf("case %d: want error", i)
		}
	}
}

func TestParseReportMultipleFiles(t *testing.T) {
	// Test: multiple files where all entries are valid should pass
	validMultiFiles := `{
  "findings": [{
    "title": "Issue in multiple files",
    "severity": "medium",
    "category": "test-issue",
    "files": [
      {"path": "file1.go", "line": 10},
      {"path": "file2.go", "line": 20}
    ],
    "evidence": "found in both",
    "recommendation": "fix both",
    "fingerprint_hint": "multi-file issue"
  }],
  "notes": ""
}`
	r, err := ParseReport([]byte(validMultiFiles))
	if err != nil {
		t.Fatalf("valid multi-file report failed: %v", err)
	}
	if len(r.Findings[0].Files) != 2 {
		t.Fatalf("expected 2 files, got %d", len(r.Findings[0].Files))
	}
}

func TestParseReportRejectsEmptyPathInLaterFile(t *testing.T) {
	// Test: multiple files where a later entry has empty path must reject
	invalidMultiFiles := `{
  "findings": [{
    "title": "Issue in multiple files",
    "severity": "medium",
    "category": "test-issue",
    "files": [
      {"path": "file1.go", "line": 10},
      {"path": "", "line": 20}
    ],
    "evidence": "found in both",
    "recommendation": "fix both",
    "fingerprint_hint": "multi-file issue"
  }],
  "notes": ""
}`
	_, err := ParseReport([]byte(invalidMultiFiles))
	if err == nil {
		t.Fatal("want error for empty path in file entry")
	}
}
