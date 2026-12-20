package gohorthelp

import (
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/cmcoffee/gohort/core/sitehelp"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/gohort/docs"
)

// pagePath is the Help page; openParam names the document open on it.
const (
	pagePath  = "/help/"
	openParam = "open"
)

// openLink is the address that opens one document on the Help page.
func openLink(id string) string { return pagePath + "?" + openParam + "=" + id }

// topics are the Help page's subjects, in the order it lists them. An
// article names its own; one naming a subject not here is listed after
// these, under its own name.
var topics = []string{
	"Getting started",
	"Your agents",
	"Working with others",
	"Connecting things",
	"Systems and code",
	"Building",
	"For administrators",
}

// referenceTopic holds the guides in docs/*.md: the reference for whoever
// runs gohort, listed for administrators only.
const referenceTopic = "Reference"

// article is one of docs/help/*.md: a task, in plain words.
type article struct {
	slug, topic, title, summary, body string
	order                             int
	admin                             bool
}

// articles reads docs/help, in the order the Help page lists them.
func articles() []article {
	files, _ := fs.Glob(docs.Help, "help/*.md")
	var out []article
	for _, f := range files {
		b, err := docs.Help.ReadFile(f)
		if err != nil {
			continue
		}
		out = append(out, parseArticle(strings.TrimSuffix(path.Base(f), ".md"), string(b)))
	}
	rank := map[string]int{}
	for i, t := range topics {
		rank[t] = i + 1
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri, rj := rank[out[i].topic], rank[out[j].topic]
		if ri == 0 {
			ri = len(topics) + 1
		}
		if rj == 0 {
			rj = len(topics) + 1
		}
		if ri != rj {
			return ri < rj
		}
		if out[i].topic != out[j].topic {
			return out[i].topic < out[j].topic
		}
		if out[i].order != out[j].order {
			return out[i].order < out[j].order
		}
		return out[i].title < out[j].title
	})
	return out
}

// parseArticle reads an article: a header of "key: value" lines between
// "---" lines (topic, order, admin), the "# " title, then the text, whose
// first paragraph is its summary.
func parseArticle(slug, md string) article {
	a := article{slug: slug, title: slug, topic: "More"}
	rest := md
	if strings.HasPrefix(md, "---\n") {
		if end := strings.Index(md[4:], "\n---\n"); end >= 0 {
			for _, line := range strings.Split(md[4:4+end], "\n") {
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				switch v = strings.TrimSpace(v); strings.TrimSpace(k) {
				case "topic":
					a.topic = v
				case "order":
					a.order, _ = strconv.Atoi(v)
				case "admin":
					a.admin = v == "yes" || v == "true"
				}
			}
			rest = md[4+end+5:]
		}
	}
	rest = strings.TrimLeft(rest, "\n")
	if strings.HasPrefix(rest, "# ") {
		line, after, _ := strings.Cut(rest, "\n")
		a.title = strings.TrimSpace(line[2:])
		rest = after
	}
	a.body = strings.TrimSpace(rest)
	para, _, _ := strings.Cut(a.body, "\n\n")
	a.summary = plainText(para)
	return a
}

// reference is one of docs/*.md, cut at its "## " headings for the index.
type reference struct {
	slug, title, body string
	parts             []refPart
}

type refPart struct {
	heading, text string
}

func references() []reference {
	files, _ := fs.Glob(docs.Guides, "*.md")
	sort.Strings(files)
	var out []reference
	for _, f := range files {
		b, err := docs.Guides.ReadFile(f)
		if err != nil {
			continue
		}
		out = append(out, parseReference(strings.ToLower(strings.TrimSuffix(path.Base(f), ".md")), string(b)))
	}
	return out
}

// parseReference takes the guide's "# " line as its title and cuts the rest
// at each "## ": the text before the first one is the guide's opening, under
// no heading. A heading inside a code block is text.
func parseReference(slug, md string) reference {
	r := reference{slug: slug, title: slug}
	cur := refPart{}
	var body, all []string
	flush := func() {
		cur.text = strings.TrimSpace(strings.Join(body, "\n"))
		if cur.heading != "" || cur.text != "" {
			r.parts = append(r.parts, cur)
		}
		body = nil
	}
	fence := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
		}
		switch {
		case !fence && strings.HasPrefix(line, "# ") && r.title == slug:
			r.title = strings.TrimSpace(line[2:])
			continue
		case !fence && strings.HasPrefix(line, "## "):
			flush()
			cur = refPart{heading: strings.TrimSpace(line[3:])}
		default:
			body = append(body, line)
		}
		all = append(all, line)
	}
	flush()
	r.body = strings.TrimSpace(strings.Join(all, "\n"))
	return r
}

// mdLink is a markdown link, not an image: [text](target).
var mdLink = regexp.MustCompile(`(^|[^!])\[([^\]]+)\]\(([^)\s]+)\)`)

// openLinks makes the links in a document work on the Help page. A link to
// another document of its own kind by file name (an article to an article,
// a guide to a guide, prefix "guide:" or "ref:") opens that one on the page;
// a link to a file that is not one (a design note, the README) keeps its
// words and loses the link, since it would go nowhere; a web address and an
// anchor in the page stay as they are. Code blocks are left alone. Only its
// own kind, because an article and a guide can share a name (memory.md is
// both) and a guide's link to memory.md means the guide.
func openLinks(md, prefix string, slugs map[string]bool) string {
	var out, chunk []string
	flush := func() {
		if len(chunk) > 0 {
			out = append(out, linkChunk(strings.Join(chunk, "\n"), prefix, slugs))
			chunk = nil
		}
	}
	fence := false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			flush()
			fence = !fence
			out = append(out, line)
			continue
		}
		if fence {
			out = append(out, line)
			continue
		}
		chunk = append(chunk, line)
	}
	flush()
	return strings.Join(out, "\n")
}

// linkChunk is openLinks over text with no code block in it. A link's words
// can run over a line break.
func linkChunk(text, prefix string, slugs map[string]bool) string {
	return mdLink.ReplaceAllStringFunc(text, func(m string) string {
		sub := mdLink.FindStringSubmatch(m)
		lead, words, target := sub[1], sub[2], sub[3]
		low := strings.ToLower(target)
		if strings.HasPrefix(target, "#") || strings.Contains(low, "://") || strings.HasPrefix(low, "mailto:") {
			return m
		}
		file, _, _ := strings.Cut(target, "#")
		if !strings.Contains(file, "/") && strings.HasSuffix(strings.ToLower(file), ".md") {
			if slug := strings.ToLower(strings.TrimSuffix(file, path.Ext(file))); slugs[slug] {
				return lead + "[" + words + "](" + openLink(prefix+slug) + ")"
			}
		}
		return lead + words
	})
}

// articleText and referenceText are a document's text with its links made
// to work on the Help page.
func articleText(a article, arts []article) string {
	slugs := map[string]bool{}
	for _, x := range arts {
		slugs[x.slug] = true
	}
	return openLinks(a.body, "guide:", slugs)
}

func referenceText(r reference, refs []reference) string {
	slugs := map[string]bool{}
	for _, x := range refs {
		slugs[x.slug] = true
	}
	return unwrap(openLinks(r.body, "ref:", slugs))
}

// startsBlock is whether a line of markdown starts something of its own (a
// heading, list item, quote, table row or code), so it is not the rest of
// the line before it.
var startsBlock = regexp.MustCompile(`^(#|[-*+] |\d+[.)] |>|\||` + "```" + `|    |\t)`)

// unwrap joins a paragraph's lines into one. The reference guides are
// wrapped at a fixed width in their files, and the page keeps a line break
// where it finds one, so a sentence would break where the file did. Code
// blocks, tables and lists keep their lines; a line ending in two spaces
// keeps its break.
func unwrap(md string) string {
	var out []string
	fence, joinable := false, false
	for _, line := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fence = !fence
			out, joinable = append(out, line), false
			continue
		}
		blank := strings.TrimSpace(line) == ""
		if !fence && !blank && joinable && !startsBlock.MatchString(strings.TrimLeft(line, " ")) {
			out[len(out)-1] += " " + strings.TrimLeft(line, " \t")
		} else {
			out = append(out, line)
		}
		last := out[len(out)-1]
		joinable = !fence && !blank && !strings.HasSuffix(last, "  ") &&
			!strings.HasPrefix(last, "#") && !strings.HasPrefix(strings.TrimSpace(last), "|")
	}
	return strings.Join(out, "\n")
}

var (
	mdLinkText = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	mdMarks    = strings.NewReplacer("**", "", "__", "", "`", "")
)

// plainText is a line of markdown as plain words: links become their text,
// and emphasis and code marks go.
func plainText(s string) string {
	s = mdLinkText.ReplaceAllString(s, "$1")
	return strings.Join(strings.Fields(mdMarks.Replace(s)), " ")
}

// helpEntries are the articles and the reference guides, for the index
// (core/sitehelp): each article as one place, each guide by its parts. The
// guides, and the articles for administrators, only an administrator opens.
func helpEntries() []sitehelp.Entry {
	arts, refs := articles(), references()
	var out []sitehelp.Entry
	for _, a := range arts {
		out = append(out, sitehelp.Entry{
			Area: "Help", Group: a.topic, Title: a.title, Purpose: a.summary,
			Steps: articleText(a, arts), Link: openLink("guide:" + a.slug), AdminOnly: a.admin,
		})
	}
	refSlugs := map[string]bool{}
	for _, r := range refs {
		refSlugs[r.slug] = true
	}
	for _, r := range refs {
		for _, p := range r.parts {
			title := p.heading
			if title == "" {
				title = r.title
			}
			out = append(out, sitehelp.Entry{
				Area: referenceTopic, Group: r.title, Title: title,
				Steps: openLinks(p.text, "ref:", refSlugs), Link: openLink("ref:" + r.slug), AdminOnly: true,
			})
		}
	}
	return out
}

// topicID is the id of a subject's row on the Help page.
func topicID(t string) string { return "topic:" + ui.SectionSlug(t) }
