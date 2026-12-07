package textutil

import (
	"html"
	"regexp"
	"strconv"
	"strings"
)

// FeedText reads an RSS or Atom feed as plain text: the feed's title, then
// each entry under a heading with its date and link, and its body as text.
// ok is false for a document that is not a feed, so the caller reads it the
// way it would have.
//
// A feed carries each entry's body as HTML escaped inside the XML. Read as a
// page, the escaping came undone and the markup came back as text: a search
// of a saved release feed matched <td> rows and issue-link attributes rather
// than the release notes in them (an agent's vLLM check, 2026-12-07).
//
// A feed cut off by a read limit keeps the entries before the cut and says
// it was cut; the entry the cut fell in is dropped rather than shown part
// read.
func FeedText(data []byte) (text string, ok bool) {
	root, err := parseXMLTreePartial(data)
	if root == nil {
		return "", false
	}
	var entries []*xmlNode
	title := ""
	switch root.local {
	case "feed": // Atom
		title = childText(root, "title")
		entries = childrenNamed(root, "entry")
	case "rss", "RDF": // RSS 2.0, RSS 1.0
		if ch := firstChild(root, "channel"); ch != nil {
			title = childText(ch, "title")
			entries = childrenNamed(ch, "item")
		}
		if len(entries) == 0 {
			entries = childrenNamed(root, "item")
		}
	default:
		return "", false
	}
	cut := err != nil
	if cut && len(entries) > 0 {
		entries = entries[:len(entries)-1]
	}
	var b strings.Builder
	if title != "" {
		b.WriteString("# " + title + "\n")
	}
	for _, e := range entries {
		b.WriteString("\n## " + orUntitled(childText(e, "title")) + "\n")
		var line []string
		for _, name := range []string{"updated", "published", "pubDate", "date"} {
			if d := childText(e, name); d != "" {
				line = append(line, d)
				break
			}
		}
		if link := entryLink(e); link != "" {
			line = append(line, link)
		}
		if len(line) > 0 {
			b.WriteString(strings.Join(line, " - ") + "\n")
		}
		if body := entryBody(e); body != "" {
			b.WriteString("\n" + body + "\n")
		}
	}
	if cut {
		b.WriteString("\n[The feed was cut off here, after " + strconv.Itoa(len(entries)) + " entries.]\n")
	}
	return strings.TrimSpace(b.String()), true
}

// childrenNamed is n's direct children with the given local name.
func childrenNamed(n *xmlNode, local string) []*xmlNode {
	var out []*xmlNode
	for _, c := range n.children {
		if c.local == local {
			out = append(out, c)
		}
	}
	return out
}

// childText is the text of n's first direct child with the given local name.
func childText(n *xmlNode, local string) string {
	if c := firstChild(n, local); c != nil {
		return strings.Join(strings.Fields(nodeText(c)), " ")
	}
	return ""
}

func orUntitled(s string) string {
	if s == "" {
		return "(untitled)"
	}
	return s
}

// entryLink is an entry's web address: Atom's alternate link (or its first),
// RSS's link text.
func entryLink(e *xmlNode) string {
	var first string
	for _, c := range childrenNamed(e, "link") {
		href := strings.TrimSpace(c.attrs["href"])
		if href == "" {
			if t := strings.TrimSpace(nodeText(c)); t != "" {
				return t
			}
			continue
		}
		if rel := c.attrs["rel"]; rel == "" || rel == "alternate" {
			return href
		}
		if first == "" {
			first = href
		}
	}
	return first
}

// entryBody is an entry's fullest body as text: its content, or failing that
// its summary or description.
func entryBody(e *xmlNode) string {
	for _, name := range []string{"content", "encoded", "description", "summary"} {
		if c := firstChild(e, name); c != nil {
			if body := strings.TrimSpace(nodeText(c)); body != "" {
				return htmlFragmentText(body)
			}
		}
	}
	return ""
}

var (
	fragDropRE  = regexp.MustCompile(`(?is)<(script|style)\b.*?</(script|style)>`)
	fragItemRE  = regexp.MustCompile(`(?i)<li\b[^>]*>`)
	fragHeadRE  = regexp.MustCompile(`(?i)<h([1-6])\b[^>]*>`)
	fragBreakRE = regexp.MustCompile(`(?i)<br\b[^>]*>|</?(p|div|ul|ol|table|tr|pre|blockquote|h[1-6]|section|article)\b[^>]*>`)
	fragCellRE  = regexp.MustCompile(`(?i)</t[dh]>\s*`)
	fragTagRE   = regexp.MustCompile(`<[^>]+>`)
	fragSpaceRE = regexp.MustCompile(`[ \t]+`)
)

// htmlFragmentText reads a piece of HTML as text that keeps its shape: a
// list item on its own line with a dash, a heading marked, a table row on
// one line with its cells apart, paragraphs apart. Text with no markup comes
// back as it was.
func htmlFragmentText(h string) string {
	if !strings.Contains(h, "<") {
		return strings.TrimSpace(html.UnescapeString(h))
	}
	h = fragDropRE.ReplaceAllString(h, "")
	h = fragItemRE.ReplaceAllString(h, "\n- ")
	h = fragHeadRE.ReplaceAllStringFunc(h, func(m string) string {
		n, _ := strconv.Atoi(fragHeadRE.FindStringSubmatch(m)[1])
		return "\n\n" + strings.Repeat("#", min(n+2, 6)) + " "
	})
	// Cells joined first, so the end of the row still ends its line.
	h = fragCellRE.ReplaceAllString(h, " | ")
	h = fragBreakRE.ReplaceAllString(h, "\n")
	h = fragTagRE.ReplaceAllString(h, "")
	h = html.UnescapeString(h)
	var out []string
	blank := false
	for _, line := range strings.Split(h, "\n") {
		line = strings.TrimSpace(fragSpaceRE.ReplaceAllString(line, " "))
		line = strings.TrimSpace(strings.TrimSuffix(line, " |"))
		if line == "" {
			blank = len(out) > 0
			continue
		}
		// Paragraphs apart, a list's items together.
		if blank && !(strings.HasPrefix(line, "- ") && strings.HasPrefix(out[len(out)-1], "- ")) {
			out = append(out, "")
		}
		blank = false
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}
