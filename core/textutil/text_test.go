package textutil

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// NormalizeHeadingLinks rewrites internal anchors from their link text so
// LLM slug drift can't break TOC / cross-reference links.
func TestNormalizeHeadingLinks(t *testing.T) {
	md := `Intro paragraph.

## Table of Contents
- [1. Setup](#1-setup)
- [2. Distribution & Version](#2-distribution--version)
- [3. API Keys (sensitive)](#wrong-guess)

## 1. Setup

See [3. API Keys (sensitive)](#3-api-keys-sensitive) for the secrets.
Also see [an external doc](https://example.com/#frag) and [no such heading](#missing).

## 2. Distribution & Version

## 3. API Keys (sensitive)
`
	out := NormalizeHeadingLinks(md)

	// Every link whose text matches a heading gets the renderer's slug —
	// including ones where the model guessed the anchor wrong.
	for _, want := range []string{
		"[1. Setup](#1-setup)",
		// The renderer's slug keeps the double dash from " & " — the
		// normalizer must land on the renderer's exact spelling.
		"[2. Distribution & Version](#2-distribution--version)",
		"[3. API Keys (sensitive)](#3-api-keys-sensitive)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("normalized output missing %q", want)
		}
	}
	if strings.Contains(out, "#wrong-guess") {
		t.Errorf("stale anchor survived normalization:\n%s", out)
	}
	// Non-matching and external links pass through untouched.
	if !strings.Contains(out, "[no such heading](#missing)") {
		t.Error("link with no matching heading should be untouched")
	}
	if !strings.Contains(out, "(https://example.com/#frag)") {
		t.Error("external link should be untouched")
	}
}

// Headings inside fenced code blocks don't mint slugs, so links can't be
// retargeted at phantom headings.
func TestNormalizeHeadingLinksSkipsCodeFences(t *testing.T) {
	md := "## Real\n\n```\n## Fake Heading\n```\n\n[Fake Heading](#kept-as-is)\n"
	out := NormalizeHeadingLinks(md)
	if !strings.Contains(out, "[Fake Heading](#kept-as-is)") {
		t.Errorf("code-fenced heading must not capture links:\n%s", out)
	}
}

func TestHeadingLevel(t *testing.T) {
	cases := map[string]int{
		"# h1":          1,
		"## h2":         2,
		"### h3":        3,
		"#### h4":       4,
		"##### h5":      5,
		"###### h6":     6,
		"####### nope":  0, // 7 hashes is not a heading
		"#no-space":     0,
		"text":          0,
		"#### 1. Setup": 4,
	}
	for in, want := range cases {
		if got := headingLevel(in); got != want {
			t.Errorf("headingLevel(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestMarkdownToHTML_DeepHeadings(t *testing.T) {
	md := "## Section\n\n#### 1. Node Shows NotReady\n\nSome text.\n\n##### Deeper\n\nMore."
	html := MarkdownToHTML(md)
	for _, want := range []string{"<h2", "<h4", ">1. Node Shows NotReady<", "<h5", ">Deeper<"} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in:\n%s", want, html)
		}
	}
	// The literal #### must NOT leak as text.
	if strings.Contains(html, "#### 1. Node") {
		t.Errorf("raw #### heading leaked:\n%s", html)
	}
}

// Headings inside fenced code must NOT become HTML headings or shift slugs.
func TestMarkdownToHTML_HeadingsInCode(t *testing.T) {
	md := "# Title\n\n```bash\n#### not a heading\nkubectl get nodes\n```\n\n## After"
	html := MarkdownToHTML(md)
	if !strings.Contains(html, "<pre><code>") {
		t.Errorf("code fence not rendered:\n%s", html)
	}
	if strings.Contains(html, "<h4") {
		t.Errorf("heading inside code block was parsed as a real heading:\n%s", html)
	}
}

func TestMarkdownLinks_SourcesLine(t *testing.T) {
	md := "Sources: [OneUptime: Containerize Go](https://oneuptime.com/blog/post/x/view) | [Snyk: Go](https://snyk.io/blog/containerizing-go/)"
	html := MarkdownToHTML(md)
	// Both links convert to anchors with the title as the visible text.
	if !strings.Contains(html, `<a href="https://oneuptime.com/blog/post/x/view" target="_blank" rel="noopener noreferrer">OneUptime: Containerize Go</a>`) {
		t.Errorf("first source link not converted:\n%s", html)
	}
	if !strings.Contains(html, `>Snyk: Go</a>`) {
		t.Errorf("second source link not converted:\n%s", html)
	}
	// No literal markdown-link brackets left over.
	if strings.Contains(html, "](http") {
		t.Errorf("literal markdown-link syntax leaked:\n%s", html)
	}
}

func TestMarkdownLinks_BareURLStillAutolinks(t *testing.T) {
	html := MarkdownToHTML("See https://example.com for details.")
	if !strings.Contains(html, `<a href="https://example.com"`) {
		t.Errorf("bare URL not autolinked:\n%s", html)
	}
}

func TestClip(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"short", 10, "short"},
		{"exactly10!", 10, "exactly10!"},
		{"hello world", 5, "hello..."},
		{"", 3, ""},
		{"abc", 0, "..."},
		// "é" is two bytes; a limit landing inside it drops the whole rune.
		{"café au lait", 4, "caf..."},
		{"café au lait", 5, "café..."},
		// A four-byte emoji straddling the limit.
		{"ok \U0001F3DA end", 5, "ok ..."},
	}
	for _, c := range cases {
		got := Clip(c.in, c.n)
		if got != c.want {
			t.Errorf("Clip(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
		if !utf8.ValidString(got) {
			t.Errorf("Clip(%q, %d) = %q is not valid UTF-8", c.in, c.n, got)
		}
	}
}

// A cut by bytes keeps whole characters at either end, and never more than
// it was given room for.
func TestHeadAndTailBytesKeepWholeCharacters(t *testing.T) {
	for _, c := range []struct {
		in         string
		n          int
		head, tail string
	}{
		{"short", 10, "short", "short"},
		{"café au lait", 4, "caf", "lait"},
		{"au lait café", 5, "au la", "café"},
		{"au lait café", 4, "au l", "afé"},
		{"ok \U0001F3DA end", 5, "ok ", " end"},
		{"\U0001F3DA\U0001F3DA", 5, "\U0001F3DA", "\U0001F3DA"},
		{"abc", 0, "", ""},
		{"abc", -1, "", ""},
		{"", 3, "", ""},
	} {
		h, tl := HeadBytes(c.in, c.n), TailBytes(c.in, c.n)
		if h != c.head || tl != c.tail {
			t.Errorf("%q at %d: head %q tail %q, want %q %q", c.in, c.n, h, tl, c.head, c.tail)
		}
		if !utf8.ValidString(h) || !utf8.ValidString(tl) || (c.n >= 0 && (len(h) > c.n || len(tl) > c.n)) {
			t.Errorf("%q at %d: %q %q broke a character or the limit", c.in, c.n, h, tl)
		}
	}
}

// A new session's name is its first message, trimmed and clipped; an empty
// one is still named.
func TestFirstMessageTitle(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"  how do I rotate keys?  ", 60, "how do I rotate keys?"},
		{"abcdefghij", 4, "abcd..."},
		{"   ", 60, "New session"},
		{"", 60, "New session"},
	} {
		if got := FirstMessageTitle(c.in, c.n); got != c.want {
			t.Errorf("FirstMessageTitle(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

// A one-line summary of a tool call keeps an id-shaped value whole and still
// cuts prose. The live case: a post URL is a 30-character prefix and a
// 36-character UUID, and the 60-byte cut dropped the UUID's last six.
func TestArgClipKeepsAnIDWholeAndCutsProse(t *testing.T) {
	url := "https://www.example.com/post/0b9f6c2e-4d1a-4e8b-9c3f-7a2d5e8f1b4c"
	if got := ArgClip(url); got != url {
		t.Errorf("a URL was cut: %q", got)
	}
	prose := strings.Repeat("the quick brown fox ", 5)
	if got := ArgClip(prose); got != prose[:60]+"..." {
		t.Errorf("prose must still be cut at 60: %q", got)
	}
	long := strings.Repeat("x", 250)
	if got := ArgClip(long); got != long[:200]+"..." {
		t.Errorf("a token past 200 is cut at 200: %d bytes", len(got))
	}
	if got := ArgClip("short one"); got != "short one" {
		t.Errorf("a short value is left as is: %q", got)
	}
}
