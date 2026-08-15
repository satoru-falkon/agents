package fingerprint

import "testing"

func TestNormalize(t *testing.T) {
	cases := map[string]string{
		"Export handler builds  SQL":       "export handler builds sql",
		"leak at handler.go:118 in loop":   "leak at handler.go in loop",
		"cache key deadbeefdeadbeef stale": "cache key stale",
	}
	for in, want := range cases {
		if got := Normalize(in); got != want {
			t.Errorf("Normalize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestComputeStable(t *testing.T) {
	a := Compute("security", "sql-injection", "server/export.go", "export handler builds SQL at export.go:118")
	b := Compute("security", "sql-injection", "server/export.go", "Export  handler builds SQL at export.go:200")
	if a != b {
		t.Fatal("line-number drift changed fingerprint")
	}
	if len(a) != 64 {
		t.Fatalf("len = %d", len(a))
	}
	if a == Compute("perf", "sql-injection", "server/export.go", "export handler builds SQL") {
		t.Fatal("agent must affect fingerprint")
	}
}
