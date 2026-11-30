package websearch

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// longPage is a page's text of about n characters, in words, with a
// two-byte character every so often so a cut can land inside one.
func longPage(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		if i%7 == 0 {
			b.WriteString("café ")
		} else {
			b.WriteString("word ")
		}
	}
	return strings.TrimSpace(b.String())
}

// A long page is read in parts: each says which characters it holds and how
// to read on, the next starts where the last stopped, and the last says
// nothing more. No part is cut inside a character or a word.
func TestALongPageIsReadInParts(t *testing.T) {
	text := longPage(20000)
	page := fetchedPage{text: text, meta: SourceMeta{PubDate: "2026-11-01T00:00:00Z"}}
	sess := &ToolSession{Username: "u"}

	var got strings.Builder
	offset, parts := 0, 0
	for {
		out := fetchResult(sess, "https://news.example/a", page, offset)
		parts++
		head := strings.SplitN(out, "\n\n", 2)[0]
		if !strings.HasPrefix(head, "Fetched https://news.example/a (characters ") {
			t.Fatalf("part %d header: %q", parts, head)
		}
		body := out[len(head)+2:]
		if parts == 1 && !strings.HasPrefix(body, "Published ") {
			t.Errorf("the first part should carry when the page was published: %.60q", body)
		}
		if parts > 1 && strings.HasPrefix(body, "Published ") {
			t.Error("a later part repeats the page's own notes")
		}
		if parts == 1 {
			body = body[strings.Index(body, "\n")+1:]
			body = strings.TrimLeft(body, "\n")
		}
		i := strings.Index(body, "\n\n[Truncated: ")
		if i < 0 {
			got.WriteString(body)
			break
		}
		chunk := body[:i]
		if len(chunk) > fetchPartSize || !utf8.ValidString(chunk) {
			t.Fatalf("part %d is %d bytes or cut inside a character", parts, len(chunk))
		}
		got.WriteString(chunk)
		note := body[i:]
		var next int
		if j := strings.Index(note, "offset="); j < 0 {
			t.Fatalf("part %d does not say how to read on: %q", parts, note)
		} else {
			for _, r := range note[j+len("offset="):] {
				if r < '0' || r > '9' {
					break
				}
				next = next*10 + int(r-'0')
			}
		}
		if next <= offset {
			t.Fatalf("part %d offers offset %d, not past %d", parts, next, offset)
		}
		if text[next-1] != ' ' {
			t.Errorf("part %d ends inside a word", parts)
		}
		offset = next
		if parts > 10 {
			t.Fatal("reading on never reaches the end")
		}
	}
	if parts != 3 {
		t.Errorf("a %d-character page took %d parts, want 3", len(text), parts)
	}
	if got.String() != text {
		t.Error("the parts read in order are not the page")
	}
	if out := fetchResult(sess, "https://news.example/a", page, len(text)); !strings.Contains(out, "past its end") {
		t.Errorf("an offset past the end: %q", out)
	}
	shortText := longPage(300)
	short := fetchResult(sess, "https://news.example/b", fetchedPage{text: shortText}, 0)
	if !strings.HasPrefix(short, "Fetched https://news.example/b ("+strconv.Itoa(len(shortText))+" chars):") || strings.Contains(short, "Truncated") {
		t.Errorf("a short page reads whole, as before: %q", short)
	}
}

// With a workspace, the whole page is saved there from the text already read,
// and the note names the workspace's own readers; without a tool that reads
// it, the note does not point at one.
func TestTheWholePageIsSavedForAWorkspaceToSearch(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return db }
	defer func() { AuthDB = prev }()

	text := longPage(12000)
	dir := t.TempDir()
	sess := &ToolSession{Username: "u", WorkspaceDir: dir}
	sess.SetAvailableTools([]string{"workspace", "fetch_url"})
	out := fetchResult(sess, "https://news.example/long", fetchedPage{text: text, mime: "text/html"}, 0)
	if !strings.Contains(out, "offset=") || !strings.Contains(out, `workspace(action="grep")`) {
		t.Errorf("the note should say how to read on and how to search the saved page: %q", out[strings.Index(out, "[Truncated"):])
	}
	var saved string
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			saved = string(b)
		}
		return nil
	})
	if saved != text {
		t.Errorf("the saved page is %d chars, want the whole %d", len(saved), len(text))
	}

	bare := &ToolSession{Username: "u", WorkspaceDir: t.TempDir()}
	bare.SetAvailableTools([]string{"fetch_url"})
	note := fetchResult(bare, "https://news.example/long2", fetchedPage{text: text, mime: "text/html"}, 0)
	if strings.Contains(note, "saved at") {
		t.Errorf("with nothing to read it, the saved copy is not offered: %q", note[strings.Index(note, "[Truncated"):])
	}
}

// A page read whole is kept for its later parts, for the person who read it
// only, and not past the cache's lifetime.
func TestAReadPageIsKeptForItsReader(t *testing.T) {
	keepPage("alice", "https://news.example/k", fetchedPage{text: "kept"})
	if p, ok := keptPage("alice", "https://news.example/k"); !ok || p.text != "kept" {
		t.Error("the reader's next part does not find the page")
	}
	if _, ok := keptPage("bob", "https://news.example/k"); ok {
		t.Error("another person's fetch is served a page someone else read")
	}
	keptPagesMu.Lock()
	p := keptPages[keptPageKey("alice", "https://news.example/k")]
	p.at = time.Now().Add(-fetchURLCacheTTL - time.Second)
	keptPages[keptPageKey("alice", "https://news.example/k")] = p
	keptPagesMu.Unlock()
	if _, ok := keptPage("alice", "https://news.example/k"); ok {
		t.Error("a page kept past the cache's lifetime is still served")
	}
	for i := 0; i < keptPagesMax+10; i++ {
		keepPage("alice", "https://news.example/"+string(rune('a'+i%26))+strings.Repeat("x", i), fetchedPage{text: "p"})
	}
	keptPagesMu.Lock()
	n := len(keptPages)
	keptPagesMu.Unlock()
	if n > keptPagesMax {
		t.Errorf("%d pages kept, bound is %d", n, keptPagesMax)
	}
}

// A page read through the browser, and each part of a long one, are still
// the page as a source; a later part is marked as one.
func TestEveryPartOfAPageIsReadAsTheSource(t *testing.T) {
	via := "Fetched https://news.example/a (the plain request got HTTP 403, so it was loaded in the headless browser) (6525 chars):\n\nFury in Congress\nBody."
	if got := fetchSources(nil, via); len(got) != 1 || got[0].URL != "https://news.example/a" || got[0].Part {
		t.Errorf("a page read through the browser: %+v", got)
	}
	first := "Fetched https://news.example/a (characters 1-7998 of 20000):\n\nHeadline\nBody one.\n\n[Truncated: this is up to character 7998 of 20000. For the next part, call fetch_url again with the same url and offset=7998.]"
	got := fetchSources(nil, first)
	if len(got) != 1 || got[0].Part || got[0].Text != "Headline\nBody one." {
		t.Errorf("a first part: %+v", got)
	}
	second := "Fetched https://news.example/a (characters 7999-15990 of 20000):\n\nBody two."
	if got := fetchSources(nil, second); len(got) != 1 || !got[0].Part || got[0].Text != "Body two." {
		t.Errorf("a later part: %+v", got)
	}
}
