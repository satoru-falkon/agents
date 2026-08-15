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
