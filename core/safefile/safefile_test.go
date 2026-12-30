//go:build !windows

package safefile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// A link a script left where the server reads or writes is not followed: a
// read refuses it, and a write replaces the link with the file and leaves
// what it pointed at alone. A FIFO is refused without hanging.
func TestALinkIsNeitherReadThroughNorWrittenThrough(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "server.db")
	if err := os.WriteFile(secret, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(dir, "tool.py")
	if err := os.Symlink(secret, planted); err != nil {
		t.Skip("no symlinks here")
	}
	if b, err := ReadFile(planted); err == nil {
		t.Fatalf("read through the link: %q", b)
	}
	if err := WriteFile(planted, []byte("print(1)"), 0700); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("wrote through the link: %q", b)
	}
	if info, _ := os.Lstat(planted); !info.Mode().IsRegular() {
		t.Fatal("the link is still there")
	}
	if b, err := ReadFile(planted); err != nil || string(b) != "print(1)" {
		t.Fatalf("the file: %q %v", b, err)
	}

	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Skip("no FIFOs here")
	}
	if _, err := Open(fifo); err == nil {
		t.Fatal("opened a FIFO")
	}
}

// rootFixture is a workspace, a folder beside it standing for the server's
// own data, and a file there worth protecting.
func rootFixture(t *testing.T) (ws, outside, secret string) {
	t.Helper()
	base := t.TempDir()
	ws, outside = filepath.Join(base, "ws"), filepath.Join(base, "server-data")
	if err := os.MkdirAll(filepath.Join(ws, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	secret = filepath.Join(outside, "gohort.db")
	if err := os.WriteFile(secret, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	return ws, outside, secret
}

// A folder on the path swapped for a link out of the workspace leads nowhere:
// the server writes, reads and makes folders only inside it.
func TestAFolderSwappedForALinkLeadsNowhere(t *testing.T) {
	ws, outside, secret := rootFixture(t)
	os.RemoveAll(filepath.Join(ws, "out"))
	if err := os.Symlink(outside, filepath.Join(ws, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	if err := WriteFileIn(ws, filepath.Join(ws, "out", "gohort.db"), []byte("overwritten"), 0o600); err == nil {
		t.Error("wrote through a folder link")
	}
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("the server's file was overwritten: %q", b)
	}
	if b, err := ReadFileIn(ws, "out/gohort.db"); err == nil {
		t.Errorf("read through a folder link: %q", b)
	}
	if err := MkdirAllIn(ws, filepath.Join(ws, "out", "a", "b"), 0o700); err == nil {
		t.Error("made folders through a folder link")
	}
	if _, err := os.Stat(filepath.Join(outside, "a")); err == nil {
		t.Error("a folder was made outside the workspace")
	}
}

// A link at the file itself: a read refuses it, a write replaces it and
// leaves what it pointed at alone. A path that leaves the workspace by name is
// refused, and a FIFO is refused without hanging.
func TestALinkAtTheFileInAWorkspace(t *testing.T) {
	ws, _, secret := rootFixture(t)
	planted := filepath.Join(ws, "tool.py")
	if err := os.Symlink(secret, planted); err != nil {
		t.Skip("no symlinks here")
	}
	if b, err := ReadFileIn(ws, planted); err == nil {
		t.Fatalf("read through the link: %q", b)
	}
	if err := WriteFileIn(ws, planted, []byte("print(1)"), 0o700); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("wrote through the link: %q", b)
	}
	if b, err := ReadFileIn(ws, "tool.py"); err != nil || string(b) != "print(1)" {
		t.Fatalf("the file: %q %v", b, err)
	}
	for _, out := range []string{secret, "../server-data/gohort.db", filepath.Join(ws, "..", "server-data", "gohort.db")} {
		if _, err := ReadFileIn(ws, out); err == nil {
			t.Errorf("read %s, outside the workspace", out)
		}
		if err := WriteFileIn(ws, out, []byte("x"), 0o600); err == nil {
			t.Errorf("wrote %s, outside the workspace", out)
		}
	}
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("the server's file was overwritten: %q", b)
	}
	fifo := filepath.Join(ws, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip("no FIFOs here")
	}
	if _, err := OpenIn(ws, fifo); err == nil {
		t.Fatal("opened a FIFO")
	}
}

// Ordinary use: folders made and a file written and read back, by absolute
// path or by one relative to the workspace.
func TestWritingInAWorkspace(t *testing.T) {
	ws, _, _ := rootFixture(t)
	if err := MkdirAllIn(ws, filepath.Join(ws, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := WriteFileIn(ws, filepath.Join(ws, "a", "b", "c.txt"), []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	if b, err := ReadFileIn(ws, "a/b/c.txt"); err != nil || string(b) != "hi" {
		t.Fatalf("read back: %q %v", b, err)
	}
	if err := MkdirAllIn(ws, ws, 0o700); err != nil {
		t.Errorf("the workspace itself: %v", err)
	}
}

// The race itself: a script swapping a folder for a link to the server's data
// as fast as it can, while the server writes into that folder. Nothing may
// ever land outside the workspace.
func TestASwapRacingTheWriteNeverEscapes(t *testing.T) {
	ws, outside, secret := rootFixture(t)
	out := filepath.Join(ws, "out")
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			os.RemoveAll(out)
			os.Symlink(outside, out)
			os.Remove(out)
			os.Mkdir(out, 0o700)
		}
	}()
	for i := 0; i < 3000; i++ {
		MkdirAllIn(ws, out, 0o700)
		WriteFileIn(ws, filepath.Join(out, "gohort.db"), []byte("overwritten"), 0o600)
	}
	close(stop)
	<-done
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("a write escaped the workspace: the server's file reads %q", b)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Errorf("something landed outside the workspace: %v", entries)
	}
}

// A cleanup after a failed write deletes inside the workspace only.
func TestARemoveThroughASwappedFolderDeletesNothingOutside(t *testing.T) {
	ws, outside, secret := rootFixture(t)
	os.RemoveAll(filepath.Join(ws, "out"))
	if err := os.Symlink(outside, filepath.Join(ws, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	if err := RemoveIn(ws, filepath.Join(ws, "out", "gohort.db")); err == nil {
		t.Error("removed through a folder link")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Fatalf("the server's file was deleted: %v", err)
	}
	os.WriteFile(filepath.Join(ws, "mine.txt"), []byte("x"), 0o600)
	if err := RemoveIn(ws, "mine.txt"); err != nil {
		t.Errorf("removing a file of the workspace's own: %v", err)
	}
}

// OpenFileIn is for the opens CreateIn does not cover, held to the same rule:
// no link out on the way, no link at the file, a regular file only.
func TestOpenFileInFollowsNoLinkOut(t *testing.T) {
	ws, outside, secret := rootFixture(t)
	os.RemoveAll(filepath.Join(ws, "out"))
	if err := os.Symlink(outside, filepath.Join(ws, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	if f, err := OpenFileIn(ws, filepath.Join(ws, "out", "gohort.db"), os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		f.Close()
		t.Error("opened through a folder link")
	}
	os.Symlink(secret, filepath.Join(ws, "app.log"))
	if f, err := OpenFileIn(ws, filepath.Join(ws, "app.log"), os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
		f.Close()
		t.Error("appended through a link at the file")
	}
	f, err := OpenFileIn(ws, "new.txt", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("a new file of the workspace's own: %v", err)
	}
	f.Close()
	if b, _ := os.ReadFile(secret); string(b) != "private" {
		t.Fatalf("the server's file changed: %q", b)
	}
}

// A file being replaced is never seen empty or part-written: the race that
// made an app check's Python run an empty script while another check
// rewrote the same one.
func TestAFileBeingReplacedIsAlwaysWhole(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "action.py")
	data := []byte(strings.Repeat("print('the whole script')\n", 2000))
	if err := ReplaceFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := ReplaceFile(path, data, 0700); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	bad := 0
	for i := 0; i < 3000; i++ {
		got, err := os.ReadFile(path)
		if err != nil || len(got) != len(data) {
			bad++
		}
	}
	close(stop)
	wg.Wait()
	if bad > 0 {
		t.Errorf("%d of 3000 reads saw the file missing, empty or cut short", bad)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0700 {
		t.Errorf("mode after replace: %v %v", info.Mode().Perm(), err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, ".action.py.*"))
	if len(left) != 0 {
		t.Errorf("temporary files left behind: %v", left)
	}
}

// ReplaceFile replaces a link at the path rather than writing through it,
// and refuses a folder.
func TestReplaceFileNeitherFollowsALinkNorReplacesAFolder(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "action.py")
	if err := os.Symlink(outside, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	if err := ReplaceFile(link, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("wrote through the link: %q", b)
	}
	if info, err := os.Lstat(link); err != nil || !info.Mode().IsRegular() {
		t.Errorf("the link was not replaced by a file: %v", err)
	}
	if err := ReplaceFile(dir, []byte("x"), 0600); err == nil {
		t.Error("replaced a folder")
	}
}

// A cleanup through a root lists and removes only inside it: a folder swapped
// for a link out leads nowhere, and the root itself cannot be removed.
func TestACleanupStaysInsideItsRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(outside, "keep"), []byte("x"), 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "cache")); err != nil {
		t.Skip("no symlinks here")
	}
	if _, err := ReadDirIn(root, filepath.Join(root, "cache")); err == nil {
		t.Error("listed a folder through a link out of the root")
	}
	if err := RemoveAllIn(root, filepath.Join(root, "cache", "keep")); err == nil {
		t.Error("removed through a link out of the root")
	}
	if err := RemoveAllIn(root, root); err == nil {
		t.Error("removed the root itself")
	}
	if _, err := os.Stat(filepath.Join(outside, "keep")); err != nil {
		t.Error("a file outside the root was removed")
	}

	os.MkdirAll(filepath.Join(root, "runs", "old", "deep"), 0o700)
	if entries, err := ReadDirIn(root, filepath.Join(root, "runs")); err != nil || len(entries) != 1 {
		t.Errorf("listing a real folder: %v %v", entries, err)
	}
	if err := RemoveAllIn(root, filepath.Join(root, "runs", "old")); err != nil {
		t.Errorf("removing a real folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "runs", "old")); err == nil {
		t.Error("the folder is still there")
	}
}

// A rename under a root moves nothing in from, or out to, a link that leads
// out of it, on either side.
func TestARenameStaysInsideItsRoot(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(outside, "theirs"), []byte("x"), 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Skip("no symlinks here")
	}
	os.WriteFile(filepath.Join(root, "mine"), []byte("y"), 0o600)
	if err := RenameIn(root, filepath.Join(root, "mine"), filepath.Join(root, "out", "mine")); err == nil {
		t.Error("renamed a file into a link out of the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "mine")); err == nil {
		t.Error("a file landed outside the root")
	}
	if err := RenameIn(root, filepath.Join(root, "out", "theirs"), filepath.Join(root, "taken")); err == nil {
		t.Error("renamed a file in from a link out of the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "theirs")); err != nil {
		t.Error("a file outside the root was moved")
	}
	if err := RenameIn(root, filepath.Join(root, "mine"), filepath.Join(root, "moved")); err != nil {
		t.Errorf("renaming inside the root: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "moved")); string(got) != "y" {
		t.Errorf("moved = %q", got)
	}
}

// ReadFileInLimit reads a file inside root up to its limit, refuses one over
// it as TooLarge, and refuses a link out of root.
func TestReadFileInLimit(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(root, "small"), []byte("12345"), 0o644)
	os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o644)
	os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "link"))
	if b, err := ReadFileInLimit(root, filepath.Join(root, "small"), 5); err != nil || string(b) != "12345" {
		t.Errorf("at the limit: %q %v", b, err)
	}
	var tl *TooLarge
	if _, err := ReadFileInLimit(root, "small", 4); !errors.As(err, &tl) || tl.Size != 5 {
		t.Errorf("over the limit: %v", err)
	}
	if _, err := ReadFileInLimit(root, "link", 100); err == nil {
		t.Error("a link out of root was read")
	}
}

// MkdirTempIn makes a new folder inside root, a fresh one each time, and
// never through a folder left as a link out of root.
func TestMkdirTempIn(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	os.Mkdir(filepath.Join(root, "runs"), 0o755)
	a, err := MkdirTempIn(root, filepath.Join(root, "runs"), "app-", 0o700)
	if err != nil || !strings.HasPrefix(a, filepath.Join(root, "runs", "app-")) {
		t.Fatalf("made %q %v", a, err)
	}
	if b, _ := MkdirTempIn(root, filepath.Join(root, "runs"), "app-", 0o700); b == a {
		t.Error("the same folder twice")
	}
	os.Symlink(outside, filepath.Join(root, "linked"))
	if made, err := MkdirTempIn(root, filepath.Join(root, "linked"), "app-", 0o700); err == nil {
		t.Errorf("a folder was made through a link: %s", made)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Error("something was made outside root")
	}
}
