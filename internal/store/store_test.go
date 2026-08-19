package store

import (
	"path/filepath"
	"testing"
)

func TestOpenMigrateIdempotent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "agents.sqlite")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = Open(p) // second open re-runs migration check
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.DB.Exec(`INSERT INTO kv (k, v) VALUES ('x', 'y')`); err != nil {
		t.Fatal(err)
	}
}

func TestOpenCreatesParentDir(t *testing.T) {
	// var/ is gitignored in deployments, so the first run must create it.
	p := filepath.Join(t.TempDir(), "var", "agents.sqlite")
	s, err := Open(p)
	if err != nil {
		t.Fatalf("Open with missing parent dir: %v", err)
	}
	s.Close()
}

func TestKV(t *testing.T) {
	s, _ := Open(filepath.Join(t.TempDir(), "a.sqlite"))
	defer s.Close()
	if v, _ := s.KVGet("absent"); v != "" {
		t.Fatalf("absent = %q", v)
	}
	if err := s.KVSet("wm", "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	if err := s.KVSet("wm", "2026-02-01T00:00:00Z"); err != nil {
		t.Fatal(err) // upsert
	}
	if v, _ := s.KVGet("wm"); v != "2026-02-01T00:00:00Z" {
		t.Fatalf("wm = %q", v)
	}
}
