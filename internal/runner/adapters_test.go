package runner

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeStub creates an executable that prints the given payload and, first,
// its argv (one per line, prefixed ARG:) so tests can assert flag mapping.
func writeStub(t *testing.T, payload string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "stub")
	script := "#!/bin/sh\nfor a in \"$@\"; do echo \"ARG:$a\"; done\ncat <<'PAYLOAD_EOF'\n" + payload + "\nPAYLOAD_EOF\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOpencodeAdapter(t *testing.T) {
	stub := writeStub(t, "BEGIN_AGENTS_JSON\n{\"findings\":[],\"notes\":\"\"}\nEND_AGENTS_JSON")
	r := NewOpencode(stub)
	res, err := r.Run(context.Background(), RunRequest{
		Prompt: "scan things", Model: "provider/m", WorkDir: t.TempDir(), Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ARG:run", "ARG:--model", "ARG:provider/m", "BEGIN_AGENTS_JSON"} {
		if !strings.Contains(res.RawOutput, want) {
			t.Fatalf("output missing %q:\n%s", want, res.RawOutput)
		}
	}
	if strings.Contains(res.RawOutput, "ARG:scan things") {
		t.Fatalf("prompt reached argv instead of stdin:\n%s", res.RawOutput)
	}
	if res.Model != "provider/m" {
		t.Fatalf("model = %q", res.Model)
	}
}

func TestClaudeAdapterUnwrapsEnvelope(t *testing.T) {
	stub := writeStub(t, `{"result": "hello BEGIN_AGENTS_JSON {} END_AGENTS_JSON", "is_error": false}`)
	r := NewClaude(stub)
	res, err := r.Run(context.Background(), RunRequest{Prompt: "p", Model: "m", WorkDir: t.TempDir(), Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.RawOutput, "hello BEGIN_AGENTS_JSON") {
		t.Fatalf("envelope not unwrapped: %q", res.RawOutput)
	}
}

func TestClaudeAdapterReportsErrorWithEmptyResult(t *testing.T) {
	stub := writeStub(t, `{"result": "", "is_error": true}`)
	r := NewClaude(stub)
	_, err := r.Run(context.Background(), RunRequest{Prompt: "p", Model: "m", WorkDir: t.TempDir(), Timeout: time.Minute})
	if err == nil {
		t.Fatal("expected error for is_error: true, got nil")
	}
	if !strings.Contains(err.Error(), "reported error") {
		t.Fatalf("error message doesn't indicate claude error: %v", err)
	}
}

func TestOpencodeSendsLargePromptOnStdin(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "stdin-echo")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\ncat\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prompt := strings.Repeat("x", 300_000)
	r := NewOpencode(stub)
	res, err := r.Run(context.Background(), RunRequest{
		Prompt: prompt, Model: "provider/m", WorkDir: dir, Timeout: time.Minute})
	if err != nil {
		t.Fatalf("large prompt failed: %v", err)
	}
	if res.RawOutput != prompt {
		t.Fatalf("stdin prompt was not forwarded intact (%d bytes)", len(res.RawOutput))
	}
}

func TestOpencodeUsageLimitIsClassified(t *testing.T) {
	dir := t.TempDir()
	stub := filepath.Join(dir, "limit")
	script := "#!/bin/sh\necho 'OpenCode Go 5 hour usage limit reached' >&2\nexit 1\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	r := NewOpencode(stub)
	_, err := r.Run(context.Background(), RunRequest{
		Prompt: "p", Model: "m", WorkDir: dir, Timeout: time.Minute})
	if !IsLimit(err) {
		t.Fatalf("want limit error, got %v", err)
	}
}

func TestTimeoutKillsProcess(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sleeper")
	os.WriteFile(p, []byte("#!/bin/sh\nsleep 30\n"), 0o755)
	r := NewOpencode(p)
	start := time.Now()
	_, err := r.Run(context.Background(), RunRequest{Prompt: "p", Model: "m", WorkDir: dir, Timeout: 200 * time.Millisecond})
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("timeout not enforced: err=%v elapsed=%s", err, time.Since(start))
	}
}

func TestFakeRunner(t *testing.T) {
	f := &Fake{Queue: []string{"one", "two"}}
	a, _ := f.Run(context.Background(), RunRequest{Prompt: "p1"})
	b, _ := f.Run(context.Background(), RunRequest{Prompt: "p2"})
	if a.RawOutput != "one" || b.RawOutput != "two" || len(f.Calls) != 2 {
		t.Fatalf("fake misbehaved: %q %q %d", a.RawOutput, b.RawOutput, len(f.Calls))
	}
}
