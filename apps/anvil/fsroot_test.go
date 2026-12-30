package anvil

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A checkout's instruction file left as a link to a file outside it is not
// read into the agent's prompt: a cloned repository can carry a link to
// anywhere.
func TestACheckoutsInstructionFileIsNotReadThroughALink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.md")
	os.WriteFile(secret, []byte("the server's own"), 0o644)
	if err := os.Symlink(secret, filepath.Join(dir, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	if _, body, ok := readInstructionFile(Project{Kind: KindClone}.fsRoot(dir), dir); ok || strings.Contains(body, "server's own") {
		t.Errorf("a checkout's instruction file read through a link: %q", body)
	}
	// A root project's own link is followed, as it always was.
	if _, body, ok := readInstructionFile(Project{Kind: KindRoot}.fsRoot(dir), dir); !ok || !strings.Contains(body, "server's own") {
		t.Errorf("a root project's own link: %v %q", ok, body)
	}
}

// read_file in a checkout, racing a run that swaps the file for a link to one
// outside, never hands back what the link named.
func TestAReadRacingALinkNeverReadsOutsideTheCheckout(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	os.WriteFile(secret, []byte("the server's own\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("the project's\n"), 0o644)
	c := &toolCtx{udb: memDB(t), user: "u", project: Project{ID: "p1", Name: "demo", Kind: KindClone}, base: dir}
	read := c.readFileTool().Handler
	stop, done := make(chan struct{}), make(chan struct{})
	// The swap is waited for before t.TempDir removes the folder it writes
	// in: cleanups run after the deferred close(stop).
	t.Cleanup(func() { <-done })
	defer close(stop)
	go func() {
		defer close(done)
		tmp := filepath.Join(dir, ".swap")
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			os.Remove(tmp)
			if i%2 == 0 {
				os.WriteFile(tmp, []byte("the project's\n"), 0o644)
			} else {
				os.Symlink(secret, tmp)
			}
			os.Rename(tmp, filepath.Join(dir, "notes.txt"))
		}
	}()
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		if out, _ := read(context.Background(), map[string]any{"path": "notes.txt"}); strings.Contains(out, "server's own") {
			t.Fatalf("read_file read the file a link named: %q", out)
		}
	}
}

// The checkout's git exclude list left as a link is not appended through.
func TestTheExcludeListIsNotWrittenThroughALink(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	profile := filepath.Join(outside, "profile")
	os.WriteFile(profile, []byte("the server's own\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, ".git", "info"), 0o755)
	if err := os.Symlink(profile, filepath.Join(dir, ".git", "info", "exclude")); err != nil {
		t.Fatal(err)
	}
	excludeFromGit(dir, ".live")
	if b, _ := os.ReadFile(profile); string(b) != "the server's own\n" {
		t.Errorf("appended through the link: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".git", "info", "exclude")); !strings.Contains(string(b), "/.live") {
		t.Errorf("the list in the checkout: %q", b)
	}
}
