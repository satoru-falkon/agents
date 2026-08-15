package runner

import (
	"strings"
	"testing"
)

func TestExtractJSON(t *testing.T) {
	raw := "thinking...\nBEGIN_AGENTS_JSON\n{\"a\": 1}\nEND_AGENTS_JSON\ntrailing"
	got, err := ExtractJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(got)) != `{"a": 1}` {
		t.Fatalf("got %q", got)
	}
}

func TestExtractJSONTakesLastBlock(t *testing.T) {
	raw := "BEGIN_AGENTS_JSON\n{\"draft\": true}\nEND_AGENTS_JSON\nrevised:\nBEGIN_AGENTS_JSON\n{\"final\": true}\nEND_AGENTS_JSON"
	got, _ := ExtractJSON(raw)
	if !strings.Contains(string(got), "final") {
		t.Fatalf("got %q", got)
	}
}

func TestExtractJSONMissing(t *testing.T) {
	if _, err := ExtractJSON("no markers here"); err == nil {
		t.Fatal("want error")
	}
}
