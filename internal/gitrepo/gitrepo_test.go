package gitrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// firstLine returns strings.TrimSpace of the text before the first newline.
func firstLine(s string) string {
	before, _, _ := strings.Cut(s, "\n")
	return strings.TrimSpace(before)
}

// makeOrigin creates a bare-ish origin with two commits on main and returns
// its path plus both commit SHAs.
func makeOrigin(t *testing.T) (dir, first, second string) {
	t.Helper()
	dir = t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("init", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644)
	run("add", ".")
	run("commit", "-m", "c1")
	first = firstLine(run("rev-parse", "HEAD"))
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("two"), 0o644)
	run("add", ".")
	run("commit", "-m", "c2")
	second = firstLine(run("rev-parse", "HEAD"))
	return dir, first, second
}

func TestEnsureSnapshotChangedFiles(t *testing.T) {
	origin, first, second := makeOrigin(t)
	ctx := context.Background()
	r, err := Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Snapshot(ctx, "main", true)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Remove()
	if snap.SHA != second {
		t.Fatalf("snapshot SHA = %s, want %s", snap.SHA, second)
	}
	if _, err := os.Stat(filepath.Join(snap.Dir, "b.txt")); err != nil {
		t.Fatal("snapshot missing tracked file")
	}
	files, err := r.ChangedFiles(ctx, first, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != "b.txt" {
		t.Fatalf("changed = %v", files)
	}
	// Ensure again fetches instead of failing on existing clone.
	if _, err := Ensure(ctx, origin, r.Dir()); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotRemoveCleans(t *testing.T) {
	origin, _, _ := makeOrigin(t)
	ctx := context.Background()
	r, _ := Ensure(ctx, origin, filepath.Join(t.TempDir(), "clone"))
	snap, _ := r.Snapshot(ctx, "main", true)
	if err := snap.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(snap.Dir); !os.IsNotExist(err) {
		t.Fatal("worktree dir still exists")
	}
}

func TestOpenExistingClone(t *testing.T) {
	origin, _, second := makeOrigin(t)
	ctx := context.Background()
	cloneDir := filepath.Join(t.TempDir(), "clone")
	if _, err := Ensure(ctx, origin, cloneDir); err != nil {
		t.Fatal(err)
	}

	r, err := Open(cloneDir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Snapshot(ctx, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Remove()
	if snap.SHA != second {
		t.Fatalf("snapshot SHA = %s, want %s", snap.SHA, second)
	}

	if _, err := Open(t.TempDir()); err == nil {
		t.Fatal("expected error opening dir without .git")
	}
}

func TestSnapshotLocalRefFallback(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	run("init", "-b", "main")
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one"), 0o644)
	run("add", ".")
	run("commit", "-m", "c1")
	head := firstLine(run("rev-parse", "HEAD"))

	ctx := context.Background()
	r, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := r.Snapshot(ctx, "main", false)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Remove()
	if snap.SHA != head {
		t.Fatalf("snapshot SHA = %s, want %s", snap.SHA, head)
	}
}
