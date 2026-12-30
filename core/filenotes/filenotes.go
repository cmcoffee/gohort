// Package filenotes keeps what each made file is.
//
// A file an agent makes is known by its name, and a generated name says
// nothing: a music agent's folder held generated_music.mp3 and
// generated_music-2 through -5, so neither the agent nor the person could tell
// which was "Gas Prices Are Too High", and an older song went out as the new
// one. A voice memo stopped being mistaken for a picture once it reached the
// agent as what was said; a made file gets the same, a line saying what it
// is, kept beside it and shown wherever the agent sees it.
//
// The framework records a note when a tool makes a file: what made it, when,
// and the person's words it answered. The agent may give it a title, or
// correct one. A copy into another folder (an agent handing a file back to the
// one that ran it) carries the note with it, under the copy's name.
//
// Notes live in one hidden file per folder (Sidecar), keyed by file name, so a
// note is found from the file's own path wherever the file is.
//
// Every call names root, the folder the path is in that a run may write (its
// workspace): the sidecar is read and written through it, so a folder the run
// left as a link, or swapped for one, never has a sidecar read or written
// outside it.
package filenotes

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cmcoffee/gohort/core/safefile"
)

// Sidecar is the hidden file in each folder that holds its files' notes.
const Sidecar = ".gohort-files.json"

// Note is what one made file is.
type Note struct {
	// Title is what it is called, when a tool or the agent named it ("Gas
	// Prices Are Too High").
	Title string `json:"title,omitempty"`
	// By is the tool, or agent, that made it; From is the agent it was
	// copied from, for a file handed back.
	By   string `json:"by,omitempty"`
	From string `json:"from,omitempty"`
	// Request is the person's words it answered, as they wrote them.
	Request string    `json:"request,omitempty"`
	Made    time.Time `json:"made"`
}

// mu serializes this process's read-modify-write of every sidecar. Notes are
// written when files are made and titled, rarely and briefly.
var mu sync.Mutex

// maxRequest bounds the request a note keeps: enough to tell two requests
// apart, not the whole message.
const maxRequest = 160

// Record notes the file at path as made now, keeping a title it already had
// when n names none and the title is for this version of the file. A path
// whose folder cannot be written is not noted.
//
// A tool that writes the same name every time (generated_music.mp3) remade
// the file under an old song's title: the new song went out named for the
// last one. So a title stays only while the note is at least as new as the
// file. A file named as it is made (a script naming it before its run ends)
// has a note made as new as the file by SetTitle, and keeps it.
func Record(root, path string, n Note) {
	if n.Made.IsZero() {
		n.Made = time.Now()
	}
	n.Request = clip(oneLine(n.Request), maxRequest)
	n.Title = clip(oneLine(n.Title), maxRequest)
	written := modTime(path)
	update(root, path, func(cur Note, ok bool) Note {
		if ok && n.Title == "" && !cur.Made.Before(written) {
			n.Title = cur.Title
		}
		return n
	})
}

// SetTitle names the file at path, keeping the rest of its note (or starting
// one, for a file nothing noted).
//
// The note is brought up to the file's own time when the file is newer: the
// title is for the file as it is now, which Record goes by.
func SetTitle(root, path, title string) {
	title = clip(oneLine(title), maxRequest)
	written := modTime(path)
	update(root, path, func(cur Note, ok bool) Note {
		if !ok || cur.Made.Before(written) {
			cur.Made = written
		}
		cur.Title = title
		return cur
	})
}

// Get is the note for the file at path.
func Get(root, path string) (Note, bool) {
	mu.Lock()
	defer mu.Unlock()
	n, ok := load(root, filepath.Dir(path))[filepath.Base(path)]
	return n, ok
}

// Copy gives the copy at dst (in dstRoot) the note of the file at src (in
// srcRoot), marked as handed back from agent. Nothing to copy, nothing done.
func Copy(srcRoot, src, dstRoot, dst, agent string) {
	n, ok := Get(srcRoot, src)
	if !ok {
		return
	}
	if agent != "" {
		n.From = agent
	}
	update(dstRoot, dst, func(Note, bool) Note { return n })
}

// Line is the note as one line, for a listing or a reply: the title quoted,
// then who made it and when, and the request it answered.
func (n Note) Line() string {
	var parts []string
	if n.Title != "" {
		parts = append(parts, `"`+n.Title+`"`)
	}
	made := "made"
	if n.By != "" {
		made += " by " + n.By
	}
	if n.From != "" && n.From != n.By {
		made += " (from " + n.From + ")"
	}
	if !n.Made.IsZero() {
		made += " " + n.Made.Format("Jan 2 15:04")
	}
	parts = append(parts, made)
	if n.Request != "" {
		parts = append(parts, `for "`+n.Request+`"`)
	}
	return strings.Join(parts, ", ")
}

// LineFor is Line for the file at path, or "" when it has no note.
func LineFor(root, path string) string {
	if n, ok := Get(root, path); ok {
		return n.Line()
	}
	return ""
}

// update changes one file's note under the lock, dropping notes for files
// that no longer exist while it is there.
func update(root, path string, change func(cur Note, ok bool) Note) {
	dir, name := filepath.Dir(path), filepath.Base(path)
	if name == Sidecar || name == "." || name == string(filepath.Separator) {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	notes := load(root, dir)
	cur, ok := notes[name]
	notes[name] = change(cur, ok)
	for n := range notes {
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			delete(notes, n)
		}
	}
	save(root, dir, notes)
}

// maxSidecar bounds a sidecar read: notes are lines, and the run may have
// written the file.
const maxSidecar = 4 << 20

func load(root, dir string) map[string]Note {
	notes := map[string]Note{}
	if b, err := safefile.ReadFileInLimit(root, filepath.Join(dir, Sidecar), maxSidecar); err == nil {
		json.Unmarshal(b, &notes)
	}
	return notes
}

// save writes the sidecar whole, through a temporary file, so a reader never
// sees half of one, both through root.
func save(root, dir string, notes map[string]Note) {
	b, err := json.MarshalIndent(notes, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(dir, fmt.Sprintf("%s.%d", Sidecar, time.Now().UnixNano()))
	if err := safefile.WriteFileIn(root, tmp, b, 0o644); err != nil {
		safefile.RemoveIn(root, tmp)
		return
	}
	if err := safefile.RenameIn(root, tmp, filepath.Join(dir, Sidecar)); err != nil {
		safefile.RemoveIn(root, tmp)
	}
}

func modTime(path string) time.Time {
	if info, err := os.Stat(path); err == nil {
		return info.ModTime()
	}
	return time.Now()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
}
