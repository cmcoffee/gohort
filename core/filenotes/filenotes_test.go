package filenotes

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// A made file is noted with what made it, when, and the request it answered;
// a title the agent gives is kept when the file is made again, and the line
// says all of it.
func TestANoteSaysWhatAFileIs(t *testing.T) {
	dir := t.TempDir()
	song := write(t, dir, "generated_music-6.mp3")
	at := time.Date(2026, 10, 28, 20, 6, 0, 0, time.Local)
	os.Chtimes(song, at, at)
	Record(dir, song, Note{By: "generate_music", Request: "turn this in to a country rock song,\n generate the music", Made: at})
	SetTitle(dir, song, "Gas Prices Are Too High")
	if got, want := LineFor(dir, song), `"Gas Prices Are Too High", made by generate_music Oct 28 20:06, for "turn this in to a country rock song, generate the music"`; got != want {
		t.Errorf("line:\n got %s\nwant %s", got, want)
	}
	Record(dir, song, Note{By: "generate_music", Made: at})
	if n, _ := Get(dir, song); n.Title != "Gas Prices Are Too High" {
		t.Errorf("remaking a file keeps its title: %+v", n)
	}
	if LineFor(dir, filepath.Join(dir, "never-noted.png")) != "" {
		t.Error("a file nothing noted has no line")
	}
}

// A copy into another folder carries the note, marked with whom it came from;
// a note for a file that is gone is dropped; the notes' own file is never
// noted; a long request is cut.
func TestNotesTravelAndTidy(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	src := write(t, a, "song.mp3")
	Record(a, src, Note{Title: "First", By: "generate_music", Request: strings.Repeat("word ", 100)})
	if n, _ := Get(a, src); len([]rune(n.Request)) > maxRequest {
		t.Errorf("request kept at %d runes", len([]rune(n.Request)))
	}
	dst := write(t, b, "song-2.mp3")
	Copy(a, src, b, dst, "Lyric & Music Generator")
	if n, ok := Get(b, dst); !ok || n.Title != "First" || n.From != "Lyric & Music Generator" {
		t.Errorf("the copy's note: %+v", n)
	}
	gone := write(t, a, "gone.png")
	Record(a, gone, Note{By: "image"})
	os.Remove(gone)
	Record(a, src, Note{By: "generate_music"})
	if _, ok := Get(a, gone); ok {
		t.Error("a note for a removed file is dropped when the folder's notes are next written")
	}
	Record(a, filepath.Join(a, Sidecar), Note{By: "x"})
	if _, ok := Get(a, filepath.Join(a, Sidecar)); ok {
		t.Error("the notes' own file is never noted")
	}
	SetTitle(a, write(t, a, "untracked.png"), "A cat")
	if n, _ := Get(a, filepath.Join(a, "untracked.png")); n.Title != "A cat" || n.Made.IsZero() {
		t.Errorf("titling a file nothing noted starts a note: %+v", n)
	}
}

// A file written again under the same name is a new file: the title the last
// one had does not carry over to it, so a song is not sent under the last
// song's name. Named as it is made, before it is recorded, it keeps the name.
func TestARemadeFileDoesNotKeepTheLastOnesTitle(t *testing.T) {
	dir := t.TempDir()
	song := write(t, dir, "generated_music.mp3")
	old := time.Now().Add(-time.Hour)
	os.Chtimes(song, old, old)
	SetTitle(dir, song, "Money in the Cloud")
	Record(dir, song, Note{By: "generate_music", Request: "a song about money"})
	if n, _ := Get(dir, song); n.Title != "Money in the Cloud" {
		t.Fatalf("a song named as it was made lost its name: %+v", n)
	}

	newer := time.Now().Add(time.Minute)
	os.WriteFile(song, []byte("another song"), 0o644)
	os.Chtimes(song, newer, newer)
	Record(dir, song, Note{By: "generate_music", Request: "a song about breakfast"})
	if n, _ := Get(dir, song); n.Title != "" || n.Request != "a song about breakfast" {
		t.Errorf("the remade song kept the last one's title: %+v", n)
	}

	newest := newer.Add(time.Minute)
	os.WriteFile(song, []byte("a third song"), 0o644)
	os.Chtimes(song, newest, newest)
	SetTitle(dir, song, "Breakfast at the Cafe")
	if n, _ := Get(dir, song); !n.Made.Equal(newest) {
		t.Errorf("naming a newer file left its note at %v, want %v", n.Made, newest)
	}
	Record(dir, song, Note{By: "generate_music"})
	if n, _ := Get(dir, song); n.Title != "Breakfast at the Cafe" {
		t.Errorf("a song named before it was recorded lost its name: %+v", n)
	}
}

// A folder the run left as a link out of its workspace has no sidecar read
// or written through it: the note is not kept, and nothing lands outside.
func TestANoteIsNeverKeptThroughALink(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	song := write(t, outside, "song.mp3")
	if err := os.Symlink(outside, filepath.Join(root, "out")); err != nil {
		t.Fatal(err)
	}
	through := filepath.Join(root, "out", "song.mp3")
	Record(root, through, Note{By: "generate_music"})
	SetTitle(root, through, "A title")
	if _, err := os.Stat(filepath.Join(outside, Sidecar)); err == nil {
		t.Error("a sidecar was written outside the workspace")
	}
	Record(outside, song, Note{Title: "Theirs"})
	if _, ok := Get(root, through); ok {
		t.Error("a sidecar outside the workspace was read through the link")
	}
}
