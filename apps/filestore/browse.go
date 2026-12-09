// Browsing this server's folders, for the forms that ask for a path: a
// store's folder and a command's program. The form field's Browse button
// (ui.FormField.Browse) opens a picker over this endpoint, so an admin can
// find a folder, make one, or find a program by name and read what it
// prints for --help, instead of typing a path from memory.
//
// Admin only, like the rest of this page. It lists names and reads no
// file's contents; the one thing it runs is the sandboxed help check
// (flows.Probe), with only a help flag, no network and an empty folder.
// Making a folder makes one, empty, inside a folder this server can write,
// and never in the system's own places.
package filestore

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/diskguard"
	"github.com/cmcoffee/gohort/core/flows"
	"github.com/cmcoffee/gohort/core/jsonapi"
)

// browseListCap bounds one folder's listing, and browseFindCap a search.
const (
	browseListCap = 1000
	browseFindCap = 100
)

// browseEntry is one thing in a folder, or one program a search found.
type browseEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Dir  bool   `json:"dir,omitempty"`
	// Exec marks a file this server could run.
	Exec bool `json:"exec,omitempty"`
	// Link is where a link leads, when the entry is one.
	Link string `json:"link,omitempty"`
}

// browseAnswer is a folder's listing, or a search's or a preview's answer.
type browseAnswer struct {
	Path     string        `json:"path"`
	Parent   string        `json:"parent,omitempty"`
	Entries  []browseEntry `json:"entries"`
	More     int           `json:"more,omitempty"`
	Writable bool          `json:"writable"`
	Free     uint64        `json:"free,omitempty"`
	// CanFind and CanPreview say what else this endpoint answers: a search
	// for a program by name, and what one prints for --help.
	CanFind    bool   `json:"can_find,omitempty"`
	CanPreview bool   `json:"can_preview,omitempty"`
	Text       string `json:"text,omitempty"`
}

type mkdirReq struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// handleBrowse answers ?path= (list a folder), ?find= (search for a
// program) and ?preview= (what a program prints for --help).
func (T *FileStoreApp) handleBrowse(c *jsonapi.Call) (any, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	q := c.R.URL.Query()
	if p := strings.TrimSpace(q.Get("preview")); p != "" {
		return browsePreview(c.R.Context(), p)
	}
	if f := strings.TrimSpace(q.Get("find")); f != "" {
		return browseFind(f), nil
	}
	return browseList(q.Get("path"), q.Get("mode") == "folder")
}

// handleMkdir makes one new, empty folder.
func (T *FileStoreApp) handleMkdir(c *jsonapi.Call, req mkdirReq) (any, error) {
	if err := requireAdmin(c); err != nil {
		return nil, err
	}
	p, err := browseMkdir(req.Path, req.Name)
	if err != nil {
		return nil, err
	}
	Log("[filestore] %s made the folder %s", c.User, p)
	return map[string]string{"path": p}, nil
}

// browseStart is where a listing starts when none is asked for: the root,
// or the drive the server runs on off Unix.
func browseStart() string {
	if runtime.GOOS == "windows" {
		if wd, err := os.Getwd(); err == nil {
			return filepath.VolumeName(wd) + `\`
		}
	}
	return "/"
}

// browseList lists the folder at path: folders first, then files, by name.
// foldersOnly leaves files out, for a picker choosing a folder. A path that
// is a file lists the folder holding it, so a picker opened on a filled-in
// program path starts beside it.
func browseList(path string, foldersOnly bool) (browseAnswer, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		path = browseStart()
	}
	if !filepath.IsAbs(path) {
		return browseAnswer{}, jsonapi.BadRequest("give a full path, from the top: " + browseStart())
	}
	path = filepath.Clean(path)
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		path = filepath.Dir(path)
	}
	// A path that is not there yet lists the nearest folder above it that is,
	// so a half-typed path still opens somewhere useful.
	for {
		if fi, err := os.Stat(path); err == nil && fi.IsDir() {
			break
		}
		up := filepath.Dir(path)
		if up == path {
			break
		}
		path = up
	}
	ents, err := os.ReadDir(path)
	if err != nil {
		return browseAnswer{}, jsonapi.BadRequest("cannot open " + path + ": " + plainFSError(err))
	}
	out := browseAnswer{Path: path, Entries: []browseEntry{}, CanFind: true, CanPreview: true}
	if up := filepath.Dir(path); up != path {
		out.Parent = up
	}
	out.Writable = cleanupBlocker(path) == ""
	if sp, ok := diskguard.Of(path); ok {
		out.Free = sp.Free
	}
	for _, d := range ents {
		e := entryOf(filepath.Join(path, d.Name()), d)
		if foldersOnly && !e.Dir {
			continue
		}
		out.Entries = append(out.Entries, e)
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	if len(out.Entries) > browseListCap {
		out.More = len(out.Entries) - browseListCap
		out.Entries = out.Entries[:browseListCap]
	}
	return out, nil
}

// entryOf describes one directory entry, following a link to say what it
// leads to.
func entryOf(p string, d fs.DirEntry) browseEntry {
	e := browseEntry{Name: d.Name(), Path: p}
	fi, err := os.Stat(p) // follows a link
	if d.Type()&fs.ModeSymlink != 0 {
		if to, lerr := os.Readlink(p); lerr == nil {
			e.Link = to
		}
	}
	if err != nil {
		return e
	}
	e.Dir = fi.IsDir()
	e.Exec = fi.Mode().IsRegular() && runnable(p, fi)
	return e
}

// runnable is whether this server could run the file: an execute bit on
// Unix, a program's extension elsewhere.
func runnable(p string, fi fs.FileInfo) bool {
	if runtime.GOOS == "windows" {
		switch strings.ToLower(filepath.Ext(p)) {
		case ".exe", ".bat", ".cmd", ".com", ".ps1":
			return true
		}
		return false
	}
	return fi.Mode().Perm()&0o111 != 0
}

// browseFindDirs are where a program is looked for: the server's PATH, then
// the usual places one is installed by hand.
func browseFindDirs() []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(d string) {
		d = filepath.Clean(d)
		if d == "" || d == "." || seen[d] {
			return
		}
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		add(d)
	}
	if runtime.GOOS == "windows" {
		return dirs
	}
	for _, d := range []string{"/usr/local/bin", "/usr/local/sbin", "/usr/bin", "/usr/sbin", "/bin", "/sbin"} {
		add(d)
	}
	if opt, err := os.ReadDir("/opt"); err == nil {
		add("/opt")
		for _, o := range opt {
			if !o.IsDir() {
				continue
			}
			add(filepath.Join("/opt", o.Name()))
			add(filepath.Join("/opt", o.Name(), "bin"))
			add(filepath.Join("/opt", o.Name(), "sbin"))
		}
	}
	return dirs
}

// browseFind is the programs whose names hold name, case aside, from
// browseFindDirs: an exact name first, then by path.
func browseFind(name string) browseAnswer {
	return findIn(browseFindDirs(), name)
}

func findIn(dirs []string, name string) browseAnswer {
	want := strings.ToLower(strings.TrimSpace(name))
	out := browseAnswer{Entries: []browseEntry{}, CanFind: true, CanPreview: true}
	seen := map[string]bool{}
	for _, d := range dirs {
		ents, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, de := range ents {
			if !strings.Contains(strings.ToLower(de.Name()), want) {
				continue
			}
			e := entryOf(filepath.Join(d, de.Name()), de)
			if e.Dir || !e.Exec || seen[e.Path] {
				continue
			}
			seen[e.Path] = true
			out.Entries = append(out.Entries, e)
		}
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		ae, be := strings.EqualFold(a.Name, want), strings.EqualFold(b.Name, want)
		if ae != be {
			return ae
		}
		return a.Path < b.Path
	})
	if len(out.Entries) > browseFindCap {
		out.More = len(out.Entries) - browseFindCap
		out.Entries = out.Entries[:browseFindCap]
	}
	return out
}

// browsePreview is what the program at p prints for --help, read in the
// sandbox System Hooks checks programs in.
func browsePreview(ctx context.Context, p string) (browseAnswer, error) {
	if !filepath.IsAbs(p) {
		return browseAnswer{}, jsonapi.BadRequest("give the program's full path")
	}
	p = filepath.Clean(p)
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	text, err := flows.Probe(ctx, p, "--help")
	if err != nil {
		return browseAnswer{Path: p, Entries: []browseEntry{}, Text: "Could not read its help: " + err.Error() +
			" It runs in a sandbox that may not see every folder on this server, so a program can work as a command and still not show here."}, nil
	}
	return browseAnswer{Path: p, Entries: []browseEntry{}, Text: text}, nil
}

// browseSystemDirs are where a folder is never made: the system's own.
var browseSystemDirs = []string{"/proc", "/sys", "/dev", "/etc", "/boot", "/usr", "/bin", "/sbin", "/lib", "/lib32", "/lib64", "/libx32", "/run"}

// browseMkdir makes the folder name inside parent: one new, empty folder,
// in a folder this server can write, outside the system's own places.
func browseMkdir(parent, name string) (string, error) {
	parent = strings.TrimSpace(parent)
	name = strings.TrimSpace(name)
	if !filepath.IsAbs(parent) {
		return "", jsonapi.BadRequest("give the full path of the folder to make it in")
	}
	parent = filepath.Clean(parent)
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, 0) {
		return "", jsonapi.BadRequest("a folder name is one name, with no slashes")
	}
	if fi, err := os.Stat(parent); err != nil || !fi.IsDir() {
		return "", jsonapi.BadRequest(parent + " is not a folder here")
	}
	if inSystemDir(parent) {
		return "", jsonapi.Forbidden("folders are not made in " + parent + ": it is one of the system's own places")
	}
	if why := cleanupBlocker(parent); why != "" {
		return "", jsonapi.Forbidden("this server cannot make a folder in " + parent + ": it has no permission to write there")
	}
	p := filepath.Join(parent, name)
	if err := os.Mkdir(p, 0o755); err != nil {
		if os.IsExist(err) {
			return "", jsonapi.BadRequest(p + " is already there")
		}
		return "", jsonapi.BadRequest("could not make " + p + ": " + plainFSError(err))
	}
	return p, nil
}

// inSystemDir is whether p is the root, or at or under a system place. A
// link is followed first, so a link into one is refused as the place is.
func inSystemDir(p string) bool {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		p = real
	}
	if p == "/" || (runtime.GOOS == "windows" && p == filepath.VolumeName(p)+`\`) {
		return true
	}
	for _, s := range browseSystemDirs {
		if p == s || strings.HasPrefix(p, s+"/") {
			return true
		}
	}
	return false
}

// plainFSError is a file error without the path the message already names.
func plainFSError(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}
