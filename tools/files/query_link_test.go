package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// A workspace file read by the query helpers, swapped for a link to a file
// outside the workspace while it is read, never hands back what the link
// named: the file is opened through the workspace, not looked up again by
// name after the path was checked.
func TestAQueryRacingALinkNeverReadsOutside(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret.log")
	os.WriteFile(secret, []byte("the server's own\n"), 0o644)
	sess := &ToolSession{Username: "alice", WorkspaceDir: ws}
	stop, done := make(chan struct{}), make(chan struct{})
	// The swap is waited for before t.TempDir removes the folder it writes
	// in: cleanups run after the deferred close(stop).
	t.Cleanup(func() { <-done })
	defer close(stop)
	go func() {
		defer close(done)
		tmp := filepath.Join(ws, ".swap")
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			os.Remove(tmp)
			if i%2 == 0 {
				os.WriteFile(tmp, []byte("the run's\n"), 0o644)
			} else {
				os.Symlink(secret, tmp)
			}
			os.Rename(tmp, filepath.Join(ws, "app.log"))
		}
	}()
	reads := map[string]func() (string, error){
		"head":  func() (string, error) { return HeadFileWS(sess, "app.log", 5) },
		"tail":  func() (string, error) { return TailFileWS(sess, "app.log", 5) },
		"lines": func() (string, error) { return ReadLinesWS(sess, "app.log", 1, 5) },
		"grep":  func() (string, error) { return GrepFileWS(sess, "app.log", "own", 0, 5) },
		"stat":  func() (string, error) { return StatFileWS(sess, "app.log") },
	}
	for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
		for name, read := range reads {
			if out, _ := read(); strings.Contains(out, "server's own") {
				t.Fatalf("%s read the file a link named: %q", name, out)
			}
		}
	}
}
