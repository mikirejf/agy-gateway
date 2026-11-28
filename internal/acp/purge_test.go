package acp

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkDirsAreOnlyThoseOfTheRuntime(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	r := New(Options{WorkDir: work})
	dir, err := r.NewWorkDir()
	if err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other")
	for _, p := range []string{other, work, filepath.Join(work, "x"), filepath.Join(work, "..", "other"), filepath.Join(dir, "sub"), root + "/work-evil/s-1"} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		r.RemoveWorkDir(p)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed", p)
		}
		if r.EnsureWorkDir(p+"-new") == nil {
			t.Errorf("%s-new was created", p)
		}
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := r.EnsureWorkDir(dir); err != nil {
		t.Fatal(err)
	}
	r.RemoveWorkDir(dir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("a session's own directory must be removed: %v", err)
	}
}

func TestPurgeRemovesClosedSessionFromBothStateLayouts(t *testing.T) {
	dir := t.TempDir()
	const id, other = "4f2a-closed", "9c1b-open"
	var kept []string
	for _, state := range []string{"antigravity-acp", "antigravity-cli"} {
		for _, sid := range []string{id, other} {
			for _, p := range []string{
				filepath.Join(state, "conversations", sid+".db"),
				filepath.Join(state, "conversations", sid+".db-wal"),
				filepath.Join(state, "brain", sid, "artifact.md"),
				filepath.Join(state, "annotations", sid+".pbtxt"),
			} {
				p = filepath.Join(dir, p)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				if sid == other {
					kept = append(kept, p)
				}
			}
		}
	}
	New(Options{GeminiDir: dir}).PurgeSession(id)
	for _, state := range []string{"antigravity-acp", "antigravity-cli"} {
		for _, p := range []string{
			filepath.Join(state, "conversations", id+".db"),
			filepath.Join(state, "conversations", id+".db-wal"),
			filepath.Join(state, "brain", id),
			filepath.Join(state, "annotations", id+".pbtxt"),
		} {
			if _, err := os.Stat(filepath.Join(dir, p)); !os.IsNotExist(err) {
				t.Errorf("%s was not purged: %v", p, err)
			}
		}
	}
	for _, p := range kept {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("another session's file was removed: %s", p)
		}
	}
}
