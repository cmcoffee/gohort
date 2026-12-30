package anvil

import (
	"os"
	"path/filepath"

	"github.com/cmcoffee/gohort/core/safefile"
)

// fsRoot is the folder a project's files are read and written through.
//
// resolvePath proves a path is inside the project when it is asked, but the
// read or write that follows looks the path up again, and a checkout is
// written by what runs in it (checks, app runs): a folder or file there
// swapped for a link in between would have the read hand back, or the write
// land, wherever the link led. Through the checkout's folder as a root
// (safefile), no step of the path is followed out of it.
//
// Empty for a root project: a tree an admin registered follows its own
// links on purpose (followsOwnSymlinks), so its paths are used as they are.
type fsRoot string

// fsRoot is where p's files at base are read and written through.
func (p Project) fsRoot(base string) fsRoot {
	if p.followsOwnSymlinks() {
		return ""
	}
	// resolvePath answers with links resolved, so the root is resolved too.
	if real, err := filepath.EvalSymlinks(base); err == nil {
		return fsRoot(real)
	}
	return fsRoot(filepath.Clean(base))
}

// checkoutRoot is base as a checkout's root, for code that only ever works
// on a checkout gohort made (an app's): never a root project's own links.
func checkoutRoot(base string) fsRoot { return Project{}.fsRoot(base) }

// root is where this tool context's project files are read and written.
func (c *toolCtx) root() fsRoot { return c.project.fsRoot(c.base) }

func (r fsRoot) readFile(abs string) ([]byte, error) {
	if r == "" {
		return os.ReadFile(abs)
	}
	return safefile.ReadFileIn(string(r), abs)
}

func (r fsRoot) open(abs string) (*os.File, error) {
	if r == "" {
		return os.Open(abs)
	}
	return safefile.OpenIn(string(r), abs)
}

// writeFile writes data to abs, created with perm when new; a file already
// there keeps its own permission bits.
func (r fsRoot) writeFile(abs string, data []byte, perm os.FileMode) error {
	if r == "" {
		return os.WriteFile(abs, data, perm)
	}
	return safefile.WriteFileIn(string(r), abs, data, perm)
}

func (r fsRoot) mkdirAll(dir string, perm os.FileMode) error {
	if r == "" {
		return os.MkdirAll(dir, perm)
	}
	return safefile.MkdirAllIn(string(r), dir, perm)
}

func (r fsRoot) remove(abs string) error {
	if r == "" {
		return os.Remove(abs)
	}
	return safefile.RemoveIn(string(r), abs)
}
