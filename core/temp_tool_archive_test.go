package core

import (
	"os"
	"path/filepath"
	"testing"
)

// A tool's state is copied into the sandbox before a run and back after it.
// A folder on either side that is a link out, planted before the copy reached
// it, is not written through.
func TestAToolStateCopyWritesThroughNoLink(t *testing.T) {
	src, dst, outside := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "cache", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Only the folder inside: a file beside it would be refused first, and
	// the folder is what a plain MkdirAll would make outside.
	if err := os.WriteFile(filepath.Join(src, "cache", "sub", "state.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "top.json"), []byte(`{"n":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dst, "cache")); err != nil {
		t.Fatal(err)
	}
	if err := copyTree(src, dst); err == nil {
		t.Errorf("a copy through a planted link did not fail")
	}
	if left, _ := os.ReadDir(outside); len(left) != 0 {
		t.Fatalf("the copy wrote through the link, out of the state folder: %v", left)
	}

	// A link at a file's own name is not written through either.
	dst2 := t.TempDir()
	target := filepath.Join(outside, "victim")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dst2, "top.json")); err != nil {
		t.Fatal(err)
	}
	copyTree(src, dst2)
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Fatalf("the copy wrote through a link at a file's name: %q", b)
	}

	// Without a link it copies as always.
	clean := t.TempDir()
	if err := copyTree(src, clean); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(clean, "cache", "sub", "state.json")); err != nil || string(b) != `{}` {
		t.Errorf("the copy holds %q, %v", b, err)
	}
}
