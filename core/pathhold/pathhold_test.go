package pathhold

import (
	"os"
	"path/filepath"
	"testing"
)

// A held folder is in use, and so is anything inside it and any folder it is
// inside; a sibling is not, and a release ends the hold once every holder has
// let go.
func TestHolds(t *testing.T) {
	r1 := Hold("/stores/intake/CASE-1/prepared")
	if !InUse("/stores/intake/CASE-1") || !InUse("/stores/intake/CASE-1/prepared") || !InUse("/stores/intake/CASE-1/prepared/x.log") {
		t.Error("a held folder, its parent or its contents read as free")
	}
	if InUse("/stores/intake/CASE-10") || InUse("/stores/intake/CASE-2") {
		t.Error("a sibling (or a name that only shares a prefix) read as in use")
	}
	r2 := Hold("/stores/intake/CASE-1/prepared/")
	r1()
	r1()
	if !InUse("/stores/intake/CASE-1") {
		t.Error("released while a second holder still had it")
	}
	r2()
	if InUse("/stores/intake/CASE-1") {
		t.Error("still in use after every holder let go")
	}
	all := HoldAll("/a/one", "/b/two")
	if !InUse("/a") || !InUse("/b/two") {
		t.Error("HoldAll did not hold each path")
	}
	all()
	if InUse("/a") || InUse("/b") {
		t.Error("HoldAll's release left a hold")
	}
}

// A folder reached through a symlink is the same folder: a hold taken on one
// spelling is seen by a sweep that walks the other, as on macOS, where every
// temp folder is both /var/... and /private/var/.... That holds for a folder
// that does not exist yet too.
func TestAHoldIsSeenThroughASymlink(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("no symlinks here:", err)
	}
	os.MkdirAll(filepath.Join(real, "CASE-1"), 0o755)
	release := Hold(filepath.Join(link, "CASE-1", "prepared"))
	if !InUse(filepath.Join(real, "CASE-1")) {
		t.Error("a hold through the link was not seen at the real path")
	}
	release()
	release = Hold(filepath.Join(real, "CASE-2", "staging"))
	defer release()
	if !InUse(filepath.Join(link, "CASE-2")) {
		t.Error("a hold at the real path was not seen through the link")
	}
	if InUse(filepath.Join(link, "CASE-1")) {
		t.Error("a released hold is still seen")
	}
}
