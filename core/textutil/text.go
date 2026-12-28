package textutil

import (
	"fmt"
	"html"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Precompiled regex patterns for URL/citation extraction.
//
// URL bodies allow one level of balanced parens so real-world links like
// Lancet DOIs `PIIS2542-5196(25)00054-X`, Wikipedia titles `Foo_(disambiguation)`,
// and MSDN paths don't truncate at the first inner `)`. Go's RE2 can't do
// recursive balance, so we only handle one nested pair — deeper nesting is
// rare enough to accept as a known limit.
var (
	BareURLPattern   = regexp.MustCompile(`https?://(?:[^\s\(\)\]>"]|\([^\s\)\]>"]*\))+`)
	MDLinkPattern    = regexp.MustCompile(`\[((?:[^\[\]]|\[[^\]]*\])*)\]\((https?://(?:[^\s\(\)\x00]|\([^\s\)\x00]*\))+)\)`)
	TaggedSrcPattern = regexp.MustCompile(`^\[(\d+)\]\s*\[((?:[^\[\]]|\[[^\]]*\])*)\]\((https?://(?:[^\(\)\n]|\([^\)\n]*\))+)\)`)
	CiteRefPattern   = regexp.MustCompile(`\[(\d+)\]`)
	DomainPattern    = regexp.MustCompile(`https?://([^\s/\)\]>"]+)`)
	// inlineLinkPattern catches markdown links to non-http targets:
	// TOC anchors `[Setup](#setup)`, relative paths `[Manual](./docs.md)`,
	// mailto links `[Mail](mailto:foo@bar)`. Runs as a second pass after
	// MDLinkPattern so external URLs already replaced are skipped (the
	// HTML they emit has no remaining `[text](url)` shape).
	// Restricts the URL part to non-paren / non-whitespace chars to
	// avoid swallowing trailing prose punctuation.
	inlineLinkPattern = regexp.MustCompile(`\[([^\]\n]+)\]\(([^\s)\x00]+)\)`)
)

// mdImagePattern matches a markdown image, ![alt](url). Run before the link
// passes, which would otherwise read it as "!" and a link.
var mdImagePattern = regexp.MustCompile(`!\[([^\]\n]*)\]\(([^\s)\x00]+)\)`)

// inlineImageDataRE is the embedded-image form an <img> may carry: a base64
// raster in one of the types every browser shows. No SVG (it can carry script).
var inlineImageDataRE = regexp.MustCompile(`^data:image/(png|jpeg|gif|webp);base64,[A-Za-z0-9+/=]+$`)

// safeInlineImageURL reports whether a markdown image may render as an <img>.
// Only this server's own paths and embedded rasters do. Anything else stays a
// link, because the renderer also draws model output: an image is fetched the
// moment the page shows it, so a remote one in an injected reply
// (![](https://elsewhere/?q=<secret>)) would carry data off without a click.
func safeInlineImageURL(url string) bool {
	if strings.HasPrefix(url, "/") && !strings.HasPrefix(url, "//") && !strings.Contains(url, "\\") {
		return true
	}
	return inlineImageDataRE.MatchString(url)
}

// Clip shortens s to at most n bytes followed by "...", and returns s as is
// when it already fits. The cut lands on a rune boundary: slicing bytes
// splits any multi-byte character straddling the limit and leaves invalid
// UTF-8 behind, which shows as a replacement glyph in a title or a log line.
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return HeadBytes(s, n) + "..."
}

// HeadBytes is the start of s, at most n bytes of it, ending on a whole
// character. A cut written s[:n] splits any multi-byte character straddling
// the limit, and the half left behind is invalid UTF-8: a replacement glyph
// on the page, and a byte a model reads as garbage. Each truncator adds its
// own marker after this.
func HeadBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < 0 {
		n = 0
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// TailBytes is the end of s, at most n bytes of it, starting on a whole
// character: HeadBytes for a cut that keeps the last part.
func TailBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n < 0 {
		n = 0
	}
	from := len(s) - n
	for from < len(s) && !utf8.RuneStart(s[from]) {
		from++
	}
	return s[from:]
}

// ArgClip is one string argument of a tool call as a one-line summary shows
// it. Prose is cut at 60 bytes. A value with no whitespace in it (a URL, an
// id, a path) is kept whole up to 200, because a cut one points at nothing:
// a post URL ends in a 36-character UUID and lost its last six characters.
func ArgClip(s string) string {
	if !strings.ContainsAny(s, " \t\r\n") {
		return Clip(s, 200)
	}
	return Clip(s, 60)
}

// ReplyClip is a model reply as an error or a log line quotes it: on one
// line, meta tags taken out, the first n bytes, quoted, or "empty" for a
// reply with no text. For a check whose reply could not be read, so the
// reason says what came back rather than only that it was not the shape.
func ReplyClip(reply string, n int) string {
	s := strings.Join(strings.Fields(StripMetaTags(reply)), " ")
	if s == "" {
		return "empty"
	}
	return fmt.Sprintf("%q", Clip(s, n))
}

// FirstMessageTitle is a session's name before it has a better one: the
// first message, trimmed and clipped to n bytes, or "New session" when the
// message is empty.
func FirstMessageTitle(msg string, n int) string {
	if t := Clip(strings.TrimSpace(msg), n); t != "" {
		return t
	}
	return "New session"
}

// HTMLEscape escapes special HTML characters.
func HTMLEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	return s
}

// HTMLUnescape reverses HTMLEscape.
func HTMLUnescape(s string) string {
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&lt;", "<")
	s = strings.ReplaceAll(s, "&gt;", ">")
	s = strings.ReplaceAll(s, "&quot;", "\"")
	s = strings.ReplaceAll(s, "&#39;", "'")
	return s
}

// inlineHTMLPassthroughRE matches common inline-formatting HTML tags
// whose full span should survive the HTML-escape step so their tags
// render correctly instead of leaking into the page as literal text.
// Covers <sup>, <sub>, and anchor tags (<a href="...">) because the
// blogger emits clickable citation superscripts that must reach the
// browser intact. Three alternates (not one parameterized pattern)
// so each non-greedy `.*?` is scoped to the matching closer — a
// single `<(sup|sub|a)>...</(sup|sub|a)>` would stop at whichever
// closer appears first and mismatched-tag breakage returns.
var inlineHTMLPassthroughRE = regexp.MustCompile(
	`<sup\b[^>]*>.*?</sup>|<sub\b[^>]*>.*?</sub>|<a\b[^>]*>.*?</a>`)

var (
	passthroughHrefRE = regexp.MustCompile(`(?i)\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s>]+))`)
	passthroughAnchor = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	passthroughTag    = regexp.MustCompile(`(?is)^<(sup|sub)\b[^>]*>(.*)</(?:sup|sub)>$`)
)

// safeHref returns href when it is a link a reader can safely follow: http,
// https, mailto, an in-page anchor, or a site-relative path. "" otherwise.
func safeHref(href string) string {
	h := strings.TrimSpace(html.UnescapeString(href))
	lower := strings.ToLower(h)
	switch {
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"),
		strings.HasPrefix(lower, "mailto:"), strings.HasPrefix(h, "#"),
		strings.HasPrefix(h, "/") && !strings.HasPrefix(h, "//"):
		return h
	}
	return ""
}

// sanitizeAnchor rebuilds one <a ...>text</a> with only a checked href and
// escaped text.
func sanitizeAnchor(attrs, inner string) string {
	text := HTMLEscape(html.UnescapeString(stripTags(inner)))
	href := ""
	if m := passthroughHrefRE.FindStringSubmatch(attrs); m != nil {
		href = safeHref(m[1] + m[2] + m[3])
	}
	if href == "" {
		return text
	}
	ext := ""
	if l := strings.ToLower(href); strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "https://") {
		ext = ` target="_blank" rel="noopener noreferrer"`
	}
	return `<a href="` + HTMLEscape(href) + `"` + ext + `>` + text + `</a>`
}

var anyTagRE = regexp.MustCompile(`(?s)<[^>]*>`)

func stripTags(s string) string { return anyTagRE.ReplaceAllString(s, "") }

// sanitizePassthroughSpan rebuilds a protected <sup>, <sub> or <a> span from
// its parts: sup/sub keep no attributes, an anchor keeps only a safe href, and
// all text is escaped. What renders is the citation superscript the pass-through
// exists for, and nothing a document's author slipped into the tag.
func sanitizePassthroughSpan(span string) string {
	if m := passthroughTag.FindStringSubmatch(span); m != nil {
		tag, inner := strings.ToLower(m[1]), m[2]
		var b strings.Builder
		last := 0
		for _, loc := range passthroughAnchor.FindAllStringSubmatchIndex(inner, -1) {
			b.WriteString(HTMLEscape(html.UnescapeString(stripTags(inner[last:loc[0]]))))
			b.WriteString(sanitizeAnchor(inner[loc[2]:loc[3]], inner[loc[4]:loc[5]]))
			last = loc[1]
		}
		b.WriteString(HTMLEscape(html.UnescapeString(stripTags(inner[last:]))))
		return "<" + tag + ">" + b.String() + "</" + tag + ">"
	}
	if m := passthroughAnchor.FindStringSubmatch(span); m != nil {
		return sanitizeAnchor(m[1], m[2])
	}
	return HTMLEscape(span)
}

// InlineMarkdownToHTML converts inline markdown (bold, italic, code) to HTML.
func InlineMarkdownToHTML(s string) string {
	// Protect approved inline HTML spans from the escape pass. Without
	// this the blogger's <sup><a href="...">18</a></sup> citations
	// reach the browser as escaped text — the tags show up as
	// "&lt;sup&gt;18&lt;/sup&gt;" instead of rendering. Extract each
	// protected span into a placeholder map keyed by a NUL-wrapped
	// sentinel that won't appear in real prose or in HTMLEscape's
	// output, escape the surrounding text, then substitute each
	// placeholder back with the original verbatim HTML.
	//
	// Each anchor this makes is parked the same way, as soon as it is made,
	// so no later pass can reach into it: the bare-URL pass used to find a
	// URL inside a link's href (or a parked span sitting just after one) and
	// write a whole anchor there, whose own href=" closed the first one's
	// attribute and left an event handler loose in the tag. A NUL in the
	// input could forge a placeholder, so there are none, and no URL pattern
	// takes one.
	s = strings.ReplaceAll(s, "\x00", "")
	var protected []string
	park := func(h string) string {
		protected = append(protected, h)
		return fmt.Sprintf("\x00HTMLPROTECT%d\x00", len(protected)-1)
	}
	s = inlineHTMLPassthroughRE.ReplaceAllStringFunc(s, func(match string) string {
		idx := len(protected)
		// Rebuilt, not kept: the span arrives from model output and from
		// documents other people can write, and a verbatim <a> kept any
		// attribute it came with (an event handler, a javascript: href).
		protected = append(protected, sanitizePassthroughSpan(match))
		return fmt.Sprintf("\x00HTMLPROTECT%d\x00", idx)
	})
	s = HTMLEscape(s)
	// Images first, so the link passes below do not read ![alt](url) as "!"
	// and a link. One that may not render (see safeInlineImageURL) is left as
	// it was and becomes a link like any other.
	s = mdImagePattern.ReplaceAllStringFunc(s, func(match string) string {
		sub := mdImagePattern.FindStringSubmatch(match)
		if sub == nil || !safeInlineImageURL(HTMLUnescape(sub[2])) {
			return match
		}
		// Parked like a protected span, so the bold / italic / code passes
		// below cannot reach into the tag (an asterisk in the alt text).
		idx := len(protected)
		protected = append(protected, `<img src="`+sub[2]+`" alt="`+sub[1]+`" loading="lazy">`)
		return fmt.Sprintf("\x00HTMLPROTECT%d\x00", idx)
	})
	// Auto-links — three forms:
	//   1) `<https://url>`    → CommonMark angle-bracket auto-link
	//   2) `<email@host>`    → mailto auto-link
	//   3) bare `https://url` in prose → GFM-style auto-link
	// These run BEFORE the [text](url) link parsers so a bare URL
	// inside a markdown link's text doesn't get double-wrapped.
	// The regexes look for `&lt;` and `&gt;` because HTMLEscape already
	// converted any literal `<` / `>`.
	autolinkAngle := regexp.MustCompile(`&lt;(https?://[^\s&\x00]+)&gt;`)
	s = autolinkAngle.ReplaceAllStringFunc(s, func(m string) string {
		u := autolinkAngle.FindStringSubmatch(m)[1]
		return park(`<a href="` + u + `" target="_blank" rel="noopener noreferrer">` + u + `</a>`)
	})
	autolinkMailAngle := regexp.MustCompile(`&lt;([^\s@&\x00]+@[^\s&\x00]+)&gt;`)
	s = autolinkMailAngle.ReplaceAllStringFunc(s, func(m string) string {
		a := autolinkMailAngle.FindStringSubmatch(m)[1]
		return park(`<a href="mailto:` + a + `">` + a + `</a>`)
	})
	// Markdown links: [text](url) → <a href="url">text</a>. These run BEFORE
	// the bare-URL autolinker below — otherwise the autolinker links the URL
	// inside `](url)` first, which breaks the [text](url) match and leaves the
	// literal brackets in the output (the "Sources: [name](url) | ..." bug).
	// Two passes:
	//   1) MDLinkPattern handles http/https URLs with one level of
	//      balanced parens (Wikipedia disambiguation paths, MSDN
	//      docs, Lancet DOIs). target="_blank" so external links open
	//      in a new tab without navigating the reader off the page.
	//   2) inlineLinkPattern catches everything else — TOC anchors
	//      ([Foo](#foo)), relative paths, mailto:, and crucially
	//      bare-domain URLs like [Github](github.com/foo) where the
	//      LLM forgot the scheme. The replacement function classifies
	//      each URL and:
	//        - leaves #anchors and /paths alone (no target=_blank)
	//        - leaves mailto: alone
	//        - prepends https:// to bare domains and adds target=_blank
	//      Without classification, bare domains rendered as relative
	//      paths resolved against the page URL — broken links.
	s = MDLinkPattern.ReplaceAllStringFunc(s, func(m string) string {
		sub := MDLinkPattern.FindStringSubmatch(m)
		return park(`<a href="` + sub[2] + `" target="_blank" rel="noopener noreferrer">` + inlineEmphasis(sub[1]) + `</a>`)
	})
	s = inlineLinkPattern.ReplaceAllStringFunc(s, func(match string) string {
		sub := inlineLinkPattern.FindStringSubmatch(match)
		if sub == nil {
			return match
		}
		text, url := inlineEmphasis(sub[1]), sub[2]
		switch {
		case strings.HasPrefix(url, "#"):
			// Internal anchor — stays in-document.
			return park(fmt.Sprintf(`<a href="%s">%s</a>`, url, text))
		case strings.HasPrefix(url, "/") && !strings.HasPrefix(url, "//") && !strings.HasPrefix(url, `/\`):
			// Relative path — leave as-is, same document context. "//" or
			// "/\" is another site, and falls to the cases below.
			return park(fmt.Sprintf(`<a href="%s">%s</a>`, url, text))
		case strings.HasPrefix(url, "mailto:"), strings.HasPrefix(url, "tel:"):
			return park(fmt.Sprintf(`<a href="%s">%s</a>`, url, text))
		case strings.Contains(url, ".") && !strings.HasPrefix(url, "/"):
			// Bare-domain or scheme-less URL — promote to https://
			// and treat as external (new tab).
			return park(fmt.Sprintf(`<a href="https://%s" target="_blank" rel="noopener noreferrer">%s</a>`, url, text))
		default:
			// Unclassifiable (javascript:, data:, a scheme we do not know):
			// the text, not a link. Linking it verbatim made any scheme a
			// script the reader clicks.
			return text
		}
	})

	// Bare URL in prose — match http/https URLs not already linked. Runs AFTER
	// markdown links, so a URL inside a [text](url) is already in an href="..."
	// (preceded by a quote) and won't re-match. Only truly loose URLs in prose
	// get autolinked. Match URLs preceded by start/whitespace/`>`/`(` (the last
	// for parenthetical "(https://...)"); the quote exclusion in the char class
	// keeps it off href values.
	bareURL := regexp.MustCompile(`(^|[\s>(])(https?://[^\s<>"'()\x00]+)`)
	s = bareURL.ReplaceAllStringFunc(s, func(m string) string {
		sub := bareURL.FindStringSubmatch(m)
		return sub[1] + park(`<a href="`+sub[2]+`" target="_blank" rel="noopener noreferrer">`+sub[2]+`</a>`)
	})
	s = inlineEmphasis(s)
	// Restore protected spans and parked anchors last, newest first: an
	// anchor parked after an image or span it holds (a linked image) brings
	// that placeholder back with it, to be restored in its turn.
	for idx := len(protected) - 1; idx >= 0; idx-- {
		s = strings.ReplaceAll(s, fmt.Sprintf("\x00HTMLPROTECT%d\x00", idx), protected[idx])
	}
	return s
}

// inlineEmphasis applies bold, inline code and italic, which a link's text
// takes before its anchor is parked, as the prose around it does after.
func inlineEmphasis(s string) string {
	// Bold.
	for strings.Contains(s, "**") {
		start := strings.Index(s, "**")
		end := strings.Index(s[start+2:], "**")
		if end < 0 {
			break
		}
		end += start + 2
		s = s[:start] + "<strong>" + s[start+2:end] + "</strong>" + s[end+2:]
	}
	// Inline code.
	for strings.Contains(s, "`") {
		start := strings.Index(s, "`")
		end := strings.Index(s[start+1:], "`")
		if end < 0 {
			break
		}
		end += start + 1
		s = s[:start] + "<code>" + s[start+1:end] + "</code>" + s[end+1:]
	}
	// Italic (after bold to avoid conflicts).
	for strings.Contains(s, "*") {
		start := strings.Index(s, "*")
		end := strings.Index(s[start+1:], "*")
		if end < 0 {
			break
		}
		end += start + 1
		s = s[:start] + "<em>" + s[start+1:end] + "</em>" + s[end+1:]
	}
	return s
}

// HeadingAnchor turns a heading's text into a slug matching GitHub /
// GFM exactly (the algorithm every LLM has internalized from training):
//   - lowercase
//   - replace each space with a dash
//   - drop every character that is not [a-z0-9-_]
//   - do NOT collapse consecutive dashes
//   - do NOT trim leading/trailing dashes
//
// Crucially, runs of dashes ARE preserved — "Distribution & Version"
// becomes "distribution--version" (space-amp-space → dash-drop-dash).
// Earlier we collapsed dashes, which produced "distribution-version"
// while the LLM wrote "distribution--version", and every link broke.
//
// Inline markdown (bold/italic/code/link) is stripped before
// slugifying so `## **Setup** Steps` matches `[Setup Steps](#setup-steps)`.
func HeadingAnchor(s string) string {
	s = regexp.MustCompile(`\[([^\]]*)\]\([^\)]*\)`).ReplaceAllString(s, "$1")
	s = regexp.MustCompile("[`*]").ReplaceAllString(s, "")
	s = strings.ToLower(s)
	var out strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			out.WriteRune(r)
		case r == ' ':
			out.WriteRune('-')
		}
	}
	return out.String()
}

// scanHeadingSlugs walks the input markdown once and assigns each
// heading its renderer slug via HeadingAnchor (lowercase, spaces to
// dashes, other punctuation dropped — consecutive dashes are KEPT, so
// "A & B" slugs to "a--b"). Duplicates get a "-N" disambiguator in
// document order — same as GitHub.
//
// Prompts no longer teach this algorithm to the LLM: writer apps run
// NormalizeHeadingLinks over article output, which recomputes every
// internal anchor from its link text, so the model only has to copy
// heading text exactly.
type headingSlug struct {
	Text string // cleaned heading text (no inline markdown)
	Slug string // GitHub-style slug
}

// NormalizeHeadingLinks rewrites internal anchor links ([text](#anchor)) so
// each anchor is the id the renderer actually assigns to the heading whose
// text matches the link text. LLMs copy heading TEXT reliably but drift on
// slug edge cases (punctuation, double dashes), so the link text is the
// trusted signal and the anchor is recomputed from it. Links whose text
// matches no heading — external anchors, hand-written ids — pass through
// untouched. Lets prompts stop teaching a character-level slug algorithm.
func NormalizeHeadingLinks(md string) string {
	headings := scanHeadingSlugs(md)
	if len(headings) == 0 {
		return md
	}
	byText := make(map[string]string, len(headings))
	for _, h := range headings {
		byText[strings.ToLower(h.Text)] = h.Slug
	}
	return internalAnchorLinkRe.ReplaceAllStringFunc(md, func(link string) string {
		m := internalAnchorLinkRe.FindStringSubmatch(link)
		if m == nil {
			return link
		}
		text := strings.TrimSpace(m[1])
		if slug, ok := byText[strings.ToLower(text)]; ok {
			return "[" + m[1] + "](#" + slug + ")"
		}
		return link
	})
}

var internalAnchorLinkRe = regexp.MustCompile(`\[([^\]\n]+)\]\(#[^)\n]*\)`)

// HeadingSlug is one heading of a markdown document: its text, without
// inline markdown, and the anchor gohort's renderer gives it.
type HeadingSlug = headingSlug

// HeadingSlugs lists a markdown document's headings in order with their
// anchors, skipping fenced code, as the renderer assigns them (duplicates
// get "-N"). For code that has to find a heading a link points at.
func HeadingSlugs(md string) []HeadingSlug { return scanHeadingSlugs(md) }

func scanHeadingSlugs(md string) []headingSlug {
	stripInline := regexp.MustCompile("[`*]")
	stripLink := regexp.MustCompile(`\[([^\]]*)\]\([^\)]*\)`)
	used := map[string]int{}
	var out []headingSlug
	in_code := false
	for _, line := range strings.Split(md, "\n") {
		line = strings.TrimSpace(line)
		// Track fenced code blocks. The renderer skips heading parsing
		// inside code blocks, so we must too — otherwise a `## foo` line
		// inside a ``` block adds a phantom slug that the render loop
		// never pops, shifting every later heading's id by one and
		// breaking every TOC link past that point.
		if strings.HasPrefix(line, "```") {
			in_code = !in_code
			continue
		}
		if in_code {
			continue
		}
		h := headingLevel(line)
		if h == 0 {
			continue
		}
		raw := strings.TrimSpace(line[h+1:])
		clean := stripLink.ReplaceAllString(raw, "$1")
		clean = stripInline.ReplaceAllString(clean, "")
		clean = strings.TrimSpace(clean)
		base := HeadingAnchor(clean)
		slug := base
		if n := used[base]; n > 0 {
			slug = fmt.Sprintf("%s-%d", base, n)
		}
		used[base]++
		out = append(out, headingSlug{Text: clean, Slug: slug})
	}
	return out
}

// resolveReferenceLinks normalizes reference-style links to the
// inline `[text](url)` form so the rest of the renderer can process
// them with one code path.
//
// Reference definitions look like:    [label]: https://url
// Reference uses look like:            [text][label]   or   [text][]
//
// The shortcut form `[text][]` reuses `text` as the label. Both
// label keys are case-insensitive per CommonMark. Definition lines
// are removed from the body so they don't render as literal text.
//
// Returns the transformed markdown. When the document contains no
// reference definitions, the original is returned unchanged.
func resolveReferenceLinks(md string) string {
	refDef := regexp.MustCompile(`(?m)^[ \t]*\[([^\]]+)\]:[ \t]+(\S+)(?:[ \t]+"[^"]*")?[ \t]*$`)
	refs := map[string]string{}
	md = refDef.ReplaceAllStringFunc(md, func(m string) string {
		sub := refDef.FindStringSubmatch(m)
		if sub != nil {
			refs[strings.ToLower(strings.TrimSpace(sub[1]))] = sub[2]
		}
		return "" // drop the definition line
	})
	if len(refs) == 0 {
		return md
	}
	// Match [text][label] and [text][] (shortcut). Label is empty or
	// a non-empty string of non-bracket chars; we look it up in refs
	// and rewrite to inline-link form for downstream processing.
	refUse := regexp.MustCompile(`\[([^\]\n]+)\]\[([^\]\n]*)\]`)
	md = refUse.ReplaceAllStringFunc(md, func(m string) string {
		sub := refUse.FindStringSubmatch(m)
		if sub == nil {
			return m
		}
		text, label := sub[1], strings.TrimSpace(sub[2])
		if label == "" {
			label = text
		}
		if url, ok := refs[strings.ToLower(label)]; ok {
			return "[" + text + "](" + url + ")"
		}
		return m // keep original; unresolved labels render as literal text
	})
	// Collapse extra blank lines left behind by stripped definitions.
	md = regexp.MustCompile(`\n{3,}`).ReplaceAllString(md, "\n\n")
	return md
}

// MarkdownToHTML converts markdown text to HTML.
// headingLevel returns the ATX heading level (1–6) of a line — the count of
// leading '#' followed by a space — or 0 when the line is not a heading. Used by
// both the renderer and the slug pre-scan so they detect the same headings (and
// their slug lists stay aligned). Caps at 6: "####### x" is not a heading.
func headingLevel(line string) int {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n >= 1 && n <= 6 && n < len(line) && line[n] == ' ' {
		return n
	}
	return 0
}

func MarkdownToHTML(md string) string {
	md = resolveReferenceLinks(md)
	headings := scanHeadingSlugs(md)
	headingIdx := 0
	var out strings.Builder
	lines := strings.Split(md, "\n")
	in_code := false
	in_list := false
	in_ol := false
	in_table := false

	// nextHeadingSlug pops a slug from the pre-scanned list. The
	// pre-scan order is the same as the render order, so popping in
	// order keeps slugs aligned with their headings.
	nextHeadingSlug := func() string {
		if headingIdx < len(headings) {
			s := headings[headingIdx].Slug
			headingIdx++
			return s
		}
		return ""
	}

	closeBlocks := func() {
		if in_list {
			out.WriteString("</ul>\n")
			in_list = false
		}
		if in_ol {
			out.WriteString("</ol>\n")
			in_ol = false
		}
		if in_table {
			out.WriteString("</tbody></table>\n")
			in_table = false
		}
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		// Code blocks.
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in_code {
				out.WriteString("</code></pre>\n")
				in_code = false
			} else {
				closeBlocks()
				out.WriteString("<pre><code>")
				in_code = true
			}
			continue
		}
		if in_code {
			// Don't add newline before the first line — prevents leading blank line.
			if !strings.HasSuffix(out.String(), "<pre><code>") {
				out.WriteString("\n")
			}
			out.WriteString(HTMLEscape(line))
			continue
		}

		stripped := strings.TrimSpace(line)

		// Tables.
		if strings.HasPrefix(stripped, "|") && strings.HasSuffix(stripped, "|") {
			// Separator row (e.g. |---|---|) — marks end of header, skip.
			isSep := true
			for _, ch := range strings.Trim(stripped, "|") {
				if ch != '-' && ch != ':' && ch != ' ' && ch != '|' {
					isSep = false
					break
				}
			}
			if isSep {
				continue
			}
			cells := strings.Split(strings.Trim(stripped, "|"), "|")
			if !in_table {
				if in_list {
					out.WriteString("</ul>\n")
					in_list = false
				}
				if in_ol {
					out.WriteString("</ol>\n")
					in_ol = false
				}
				out.WriteString("<table><thead><tr>")
				for _, cell := range cells {
					fmt.Fprintf(&out, "<th>%s</th>", InlineMarkdownToHTML(strings.TrimSpace(cell)))
				}
				out.WriteString("</tr></thead><tbody>\n")
				in_table = true
			} else {
				out.WriteString("<tr>")
				for _, cell := range cells {
					fmt.Fprintf(&out, "<td>%s</td>", InlineMarkdownToHTML(strings.TrimSpace(cell)))
				}
				out.WriteString("</tr>\n")
			}
			continue
		}
		if in_table {
			out.WriteString("</tbody></table>\n")
			in_table = false
		}

		if stripped == "" {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			continue
		}

		// Headers (# through ######) — IDs come from the pre-scan slug list
		// so headings and TOC links share a stable, predictable mapping.
		if h := headingLevel(stripped); h > 0 {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			text := stripped[h+1:]
			fmt.Fprintf(&out, "<h%d id=%q>%s</h%d>\n", h, nextHeadingSlug(), InlineMarkdownToHTML(text), h)
			continue
		}

		// Horizontal rules.
		if stripped == "---" || stripped == "***" || stripped == "___" {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			out.WriteString("<hr>\n")
			continue
		}

		// Bullet lists.
		if strings.HasPrefix(stripped, "- ") || strings.HasPrefix(stripped, "* ") {
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			if !in_list {
				out.WriteString("<ul>\n")
				in_list = true
			}
			fmt.Fprintf(&out, "<li>%s</li>\n", InlineMarkdownToHTML(stripped[2:]))
			continue
		}

		// Numbered lists.
		if len(stripped) > 2 && stripped[0] >= '0' && stripped[0] <= '9' && strings.Contains(stripped[:min(5, len(stripped))], ". ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if !in_ol {
				out.WriteString("<ol>\n")
				in_ol = true
			}
			dot := strings.Index(stripped, ". ")
			fmt.Fprintf(&out, "<li>%s</li>\n", InlineMarkdownToHTML(stripped[dot+2:]))
			continue
		}

		// Blockquote.
		if strings.HasPrefix(stripped, "> ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			fmt.Fprintf(&out, "<blockquote>%s</blockquote>\n", InlineMarkdownToHTML(stripped[2:]))
			continue
		}

		if in_list {
			out.WriteString("</ul>\n")
			in_list = false
		}
		if in_ol {
			out.WriteString("</ol>\n")
			in_ol = false
		}
		fmt.Fprintf(&out, "<p>%s</p>\n", InlineMarkdownToHTML(stripped))
	}

	if in_code {
		out.WriteString("</code></pre>\n")
	}
	if in_list {
		out.WriteString("</ul>\n")
	}
	if in_ol {
		out.WriteString("</ol>\n")
	}
	if in_table {
		out.WriteString("</tbody></table>\n")
	}
	return out.String()
}

var htmlImgTagRE = regexp.MustCompile(`(?i)<img\b[^>]*>`)

// htmlAttr returns one attribute's value from a single tag, or "".
func htmlAttr(tag, name string) string {
	m := regexp.MustCompile(`(?i)\s` + name + `\s*=\s*(?:"([^"]*)"|'([^']*)')`).FindStringSubmatch(tag)
	if m == nil {
		return ""
	}
	return m[1] + m[2]
}

// HTMLToMarkdown does a rough conversion of HTML back to markdown.
func HTMLToMarkdown(html string) string {
	s := html
	// Code blocks.
	s = regexp.MustCompile(`<pre><code>([\s\S]*?)</code></pre>`).ReplaceAllStringFunc(s, func(m string) string {
		inner := regexp.MustCompile(`<pre><code>([\s\S]*?)</code></pre>`).FindStringSubmatch(m)
		if inner == nil {
			return m
		}
		return "\n```\n" + strings.TrimSpace(HTMLUnescape(inner[1])) + "\n```\n"
	})
	// Headers.
	s = regexp.MustCompile(`<h1>(.*?)</h1>`).ReplaceAllString(s, "# $1\n")
	s = regexp.MustCompile(`<h2>(.*?)</h2>`).ReplaceAllString(s, "## $1\n")
	s = regexp.MustCompile(`<h3>(.*?)</h3>`).ReplaceAllString(s, "### $1\n")
	// Bold/italic/code.
	s = regexp.MustCompile(`<strong>(.*?)</strong>`).ReplaceAllString(s, "**$1**")
	s = regexp.MustCompile(`<em>(.*?)</em>`).ReplaceAllString(s, "*$1*")
	s = regexp.MustCompile(`<code>(.*?)</code>`).ReplaceAllStringFunc(s, func(m string) string {
		inner := regexp.MustCompile(`<code>(.*?)</code>`).FindStringSubmatch(m)
		if inner == nil {
			return m
		}
		return "`" + HTMLUnescape(inner[1]) + "`"
	})
	// Lists.
	s = regexp.MustCompile(`<li>(.*?)</li>`).ReplaceAllString(s, "- $1\n")
	s = regexp.MustCompile(`</?[ou]l>`).ReplaceAllString(s, "")
	// Blockquotes.
	s = regexp.MustCompile(`<blockquote>(.*?)</blockquote>`).ReplaceAllString(s, "> $1\n")
	// Paragraphs and breaks.
	s = regexp.MustCompile(`<p>(.*?)</p>`).ReplaceAllString(s, "$1\n\n")
	s = regexp.MustCompile(`<br\s*/?>`).ReplaceAllString(s, "\n")
	// Images, attributes in any order. They were stripped with the other tags,
	// so a page with pictures came back without them.
	s = htmlImgTagRE.ReplaceAllStringFunc(s, func(tag string) string {
		src := htmlAttr(tag, "src")
		if src == "" {
			return ""
		}
		return "![" + htmlAttr(tag, "alt") + "](" + src + ")"
	})
	// Strip remaining tags.
	s = regexp.MustCompile(`<[^>]+>`).ReplaceAllString(s, "")
	s = HTMLUnescape(s)
	for strings.Contains(s, "\n\n\n") {
		s = strings.ReplaceAll(s, "\n\n\n", "\n\n")
	}
	return strings.TrimSpace(s)
}

// ExtractURLs returns all unique URLs found in text.
func ExtractURLs(text string) []string {
	seen := make(map[string]bool)
	var urls []string
	for _, u := range BareURLPattern.FindAllString(text, -1) {
		u = strings.TrimRight(u, ".,;:)")
		if !seen[u] {
			seen[u] = true
			urls = append(urls, u)
		}
	}
	return urls
}

// ExtractDomains returns deduplicated URL domains from text.
func ExtractDomains(text string) map[string]bool {
	domains := make(map[string]bool)
	for _, m := range DomainPattern.FindAllStringSubmatch(text, -1) {
		domains[m[1]] = true
	}
	return domains
}

// CountURLs counts unique URLs in text.
func CountURLs(text string) int {
	return len(ExtractURLs(text))
}

// SplitSourcesSection splits a report at the "\n## Sources" header.
// Returns the body (everything before the header, trimmed) and the sources
// section (the header and everything after, including the leading newline).
// If no Sources section exists, returns (text, "").
func SplitSourcesSection(text string) (body string, sources string) {
	if idx := strings.Index(text, "\n## Sources"); idx >= 0 {
		return strings.TrimSpace(text[:idx]), text[idx:]
	}
	return text, ""
}

// StripSourcesSection returns text with any "\n## Sources..." section
// removed. Equivalent to SplitSourcesSection's first return value when
// you don't need to preserve the sources block.
func StripSourcesSection(text string) string {
	body, _ := SplitSourcesSection(text)
	return body
}

// StripSection removes any "\n## <name>..." section up through the next
// "\n## " header (or to end-of-string if it's the last section). Useful
// for cleaning up LLM-generated sections that should be regenerated in
// code (Sources, Confidence Level, Fact Check Notes, etc.).
func StripSection(text, name string) string {
	header := "\n## " + name
	idx := strings.Index(text, header)
	if idx < 0 {
		return text
	}
	rest := text[idx+len(header):]
	if next := strings.Index(rest, "\n## "); next >= 0 {
		return text[:idx] + rest[next:]
	}
	return text[:idx]
}

// StripUncitedSources removes source lines from the ## Sources section
// that are not referenced anywhere in the report body.
func StripUncitedSources(report string) string {
	idx := strings.Index(report, "\n## Sources")
	if idx < 0 {
		return report
	}
	body := report[:idx]
	sourcesSection := report[idx:]

	// Find all [N] references in the body, including comma-separated [N, N, N].
	cited := make(map[string]bool)
	for _, m := range CiteRefPattern.FindAllString(body, -1) {
		cited[m] = true
	}
	// Also handle [N, N, N] format.
	multiCite := regexp.MustCompile(`\[[\d,\s]+\]`)
	for _, m := range multiCite.FindAllString(body, -1) {
		for _, n := range regexp.MustCompile(`\d+`).FindAllString(m, -1) {
			cited["["+n+"]"] = true
		}
	}

	// Filter source lines — keep only cited ones.
	var filtered strings.Builder
	for _, line := range strings.Split(sourcesSection, "\n") {
		trimmed := strings.TrimSpace(line)
		if m := CiteRefPattern.FindString(trimmed); m != "" && strings.HasPrefix(trimmed, m) {
			// Drop if uncited.
			if !cited[m] {
				continue
			}
			// Drop if no URL -- not a real source.
			if !strings.Contains(trimmed, "http://") && !strings.Contains(trimmed, "https://") {
				continue
			}
		}
		filtered.WriteString(line)
		filtered.WriteString("\n")
	}

	return body + strings.TrimRight(filtered.String(), "\n")
}

// StripInternalLabels removes bracketed internal labels from a report,
// keeping only numeric source citations like [1], [2, 3].
func StripInternalLabels(report string) string {
	// Match [anything that contains letters] but not [N] or [N, N, N].
	labelPattern := regexp.MustCompile(`\[[^\]]*[a-zA-Z][^\]]*\]`)
	report = labelPattern.ReplaceAllStringFunc(report, func(match string) string {
		inner := match[1 : len(match)-1]
		// Keep if it's just numbers and commas/spaces (source citations).
		onlyNumeric := true
		for _, c := range inner {
			if c != ' ' && c != ',' && (c < '0' || c > '9') {
				onlyNumeric = false
				break
			}
		}
		if onlyNumeric {
			return match
		}
		return ""
	})
	// Clean up residue from stripped tier tags like "[blog], [social], [gov]"
	// that appeared inline. Without this, strips leave patterns like "(, , )"
	// or ", , or evidence" visible in the final prose.
	emptyParens := regexp.MustCompile(`\(\s*(?:,\s*)+\)`)
	report = emptyParens.ReplaceAllString(report, "")
	commaRuns := regexp.MustCompile(`(?:,\s*){2,}`)
	report = commaRuns.ReplaceAllString(report, ", ")
	orphanLeading := regexp.MustCompile(`(?m)(\s),\s*(and|or)\s`)
	report = orphanLeading.ReplaceAllString(report, "$1$2 ")
	return report
}

// MarkdownToConfluence converts markdown to Confluence storage format (XHTML).
// Code blocks become ac:structured-macro code blocks. Tables, blockquotes,
// and icon comments are converted to Confluence macros. Output can be pasted
// into Confluence's source editor.
func MarkdownToConfluence(md string) string {
	var out strings.Builder
	lines := strings.Split(md, "\n")
	in_code := false
	code_lang := ""
	in_list := false
	in_ol := false
	in_table := false

	for i := 0; i < len(lines); i++ {
		line := lines[i]

		// Code blocks.
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			if in_code {
				out.WriteString("]]></ac:plain-text-body></ac:structured-macro>\n")
				in_code = false
				code_lang = ""
			} else {
				if in_list {
					out.WriteString("</ul>\n")
					in_list = false
				}
				if in_ol {
					out.WriteString("</ol>\n")
					in_ol = false
				}
				if in_table {
					out.WriteString("</tbody></table>\n")
					in_table = false
				}
				code_lang = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "```"))
				if code_lang == "" {
					code_lang = "none"
				}
				fmt.Fprintf(&out, "<ac:structured-macro ac:name=\"code\"><ac:parameter ac:name=\"language\">%s</ac:parameter><ac:parameter ac:name=\"theme\">Midnight</ac:parameter><ac:plain-text-body><![CDATA[", code_lang)
				in_code = true
			}
			continue
		}
		if in_code {
			if !strings.HasSuffix(out.String(), "<![CDATA[") {
				out.WriteString("\n")
			}
			out.WriteString(line)
			continue
		}

		stripped := strings.TrimSpace(line)

		// Tables.
		if strings.HasPrefix(stripped, "|") && strings.HasSuffix(stripped, "|") {
			if strings.Contains(stripped, "---") {
				continue
			}
			cells := strings.Split(strings.Trim(stripped, "|"), "|")
			if !in_table {
				if in_list {
					out.WriteString("</ul>\n")
					in_list = false
				}
				if in_ol {
					out.WriteString("</ol>\n")
					in_ol = false
				}
				out.WriteString("<table><tbody><tr>")
				for _, cell := range cells {
					fmt.Fprintf(&out, "<th>%s</th>", InlineMarkdownToHTML(strings.TrimSpace(cell)))
				}
				out.WriteString("</tr>\n")
				in_table = true
			} else {
				out.WriteString("<tr>")
				for _, cell := range cells {
					fmt.Fprintf(&out, "<td>%s</td>", InlineMarkdownToHTML(strings.TrimSpace(cell)))
				}
				out.WriteString("</tr>\n")
			}
			continue
		}
		if in_table {
			out.WriteString("</tbody></table>\n")
			in_table = false
		}

		if stripped == "" {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			continue
		}

		// Headers.
		if strings.HasPrefix(stripped, "### ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			fmt.Fprintf(&out, "<h3>%s</h3>\n", InlineMarkdownToHTML(stripped[4:]))
			continue
		}
		if strings.HasPrefix(stripped, "## ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			fmt.Fprintf(&out, "<h2>%s</h2>\n", InlineMarkdownToHTML(stripped[3:]))
			continue
		}
		if strings.HasPrefix(stripped, "# ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			fmt.Fprintf(&out, "<h1>%s</h1>\n", InlineMarkdownToHTML(stripped[2:]))
			continue
		}

		// Icon comments → Confluence info/warning/note/tip panels.
		if strings.HasPrefix(stripped, "<!-- icon:") {
			icon := strings.TrimSuffix(strings.TrimPrefix(stripped, "<!-- icon:"), "-->")
			icon = strings.TrimSpace(icon)
			macro := "info"
			if strings.Contains(icon, "warning") || strings.Contains(icon, "caution") {
				macro = "warning"
			} else if strings.Contains(icon, "note") || strings.Contains(icon, "important") {
				macro = "note"
			} else if strings.Contains(icon, "tip") || strings.Contains(icon, "success") || strings.Contains(icon, "check") {
				macro = "tip"
			}
			var body strings.Builder
			for i+1 < len(lines) {
				next := strings.TrimSpace(lines[i+1])
				if next == "" || strings.HasPrefix(next, "#") || strings.HasPrefix(next, "<!-- icon:") {
					break
				}
				i++
				fmt.Fprintf(&body, "<p>%s</p>", InlineMarkdownToHTML(next))
			}
			fmt.Fprintf(&out, "<ac:structured-macro ac:name=\"%s\"><ac:rich-text-body>%s</ac:rich-text-body></ac:structured-macro>\n", macro, body.String())
			continue
		}

		// Blockquotes → Confluence info panel.
		if strings.HasPrefix(stripped, "> ") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			var body strings.Builder
			fmt.Fprintf(&body, "<p>%s</p>", InlineMarkdownToHTML(stripped[2:]))
			for i+1 < len(lines) && strings.HasPrefix(strings.TrimSpace(lines[i+1]), "> ") {
				i++
				fmt.Fprintf(&body, "<p>%s</p>", InlineMarkdownToHTML(strings.TrimSpace(lines[i])[2:]))
			}
			fmt.Fprintf(&out, "<ac:structured-macro ac:name=\"info\"><ac:rich-text-body>%s</ac:rich-text-body></ac:structured-macro>\n", body.String())
			continue
		}

		// Bullet lists.
		if strings.HasPrefix(stripped, "- ") || strings.HasPrefix(stripped, "* ") {
			if in_ol {
				out.WriteString("</ol>\n")
				in_ol = false
			}
			if !in_list {
				out.WriteString("<ul>\n")
				in_list = true
			}
			fmt.Fprintf(&out, "<li>%s</li>\n", InlineMarkdownToHTML(stripped[2:]))
			continue
		}

		// Numbered lists.
		if len(stripped) > 2 && stripped[0] >= '0' && stripped[0] <= '9' && strings.Contains(stripped[:3], ".") {
			if in_list {
				out.WriteString("</ul>\n")
				in_list = false
			}
			if !in_ol {
				out.WriteString("<ol>\n")
				in_ol = true
			}
			dot := strings.Index(stripped, ".")
			fmt.Fprintf(&out, "<li>%s</li>\n", InlineMarkdownToHTML(strings.TrimSpace(stripped[dot+1:])))
			continue
		}

		// Paragraph.
		if in_list {
			out.WriteString("</ul>\n")
			in_list = false
		}
		if in_ol {
			out.WriteString("</ol>\n")
			in_ol = false
		}
		fmt.Fprintf(&out, "<p>%s</p>\n", InlineMarkdownToHTML(stripped))
	}

	if in_code {
		out.WriteString("]]></ac:plain-text-body></ac:structured-macro>\n")
	}
	if in_list {
		out.WriteString("</ul>\n")
	}
	if in_ol {
		out.WriteString("</ol>\n")
	}
	if in_table {
		out.WriteString("</tbody></table>\n")
	}

	return out.String()
}
