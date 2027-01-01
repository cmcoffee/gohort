package filesystem

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cmcoffee/gohort/gohort-desktop/core"
)

// A file in an approved folder that is a link is checked by where it leads:
// opening it follows the link, so a link out of the folder wrote outside it.
// A link to nothing yet is refused, since creating it would make its target.
func TestAWriteThroughALinkIsCheckedWhereItLeads(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	core.SetAllowedWriteRoots([]string{root})
	t.Cleanup(func() { core.SetAllowedWriteRoots(nil) })
	core.RegisterFSWriteConsent(nil)
	write := (&write_file_tool{}).Handler()
	put := func(path string) error {
		_, err := write(t.Context(), map[string]any{"path": path, "content": "new"})
		return err
	}

	target := filepath.Join(outside, "kept.txt")
	if err := os.WriteFile(target, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	if err := put(filepath.Join(root, "out")); err == nil || !strings.Contains(err.Error(), "not under an approved write folder") {
		t.Errorf("a link out of the folder: %v", err)
	}
	if b, _ := os.ReadFile(target); string(b) != "old" {
		t.Errorf("the file outside was written: %q", b)
	}

	if err := os.Symlink(filepath.Join(outside, "made.txt"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := put(filepath.Join(root, "dangling")); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("a link to nothing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "made.txt")); err == nil {
		t.Error("a link to nothing made its target outside the folder")
	}

	inside := filepath.Join(root, "real.txt")
	if err := os.WriteFile(inside, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(inside, filepath.Join(root, "in")); err != nil {
		t.Fatal(err)
	}
	if err := put(filepath.Join(root, "in")); err != nil {
		t.Errorf("a link inside the folder: %v", err)
	}
	if b, _ := os.ReadFile(inside); string(b) != "new" {
		t.Errorf("the link inside did not write its file: %q", b)
	}
	if err := put(filepath.Join(root, "plain.txt")); err != nil {
		t.Errorf("a new plain file: %v", err)
	}
}
