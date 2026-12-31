// Package facttrace finds where a reply's details came from, by search.
//
// A judge reading a reply against excerpts of what a turn read cannot tell
// "nothing says this" from "it is in a part I was not shown", and on a turn
// that ran many tools most of what was read is not shown. But the text is
// all here. A detail a reader would take on trust and could check (a number,
// a date or time, a version, an id, a path or address, a quoted phrase) is
// either in what the conversation read or it is not, and that is a search,
// not a judgment.
//
// Details pulls those details out of a reply; Find looks each one up in the
// sources and says where it was. What is not found is not thereby wrong: it
// may be the reply's own working, or something the agent knows, which is
// for the agent to say and for a judge to weigh, given what the search found.
//
// Deterministic: the same reply and sources always give the same trace.
package facttrace

import (
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Detail kinds.
const (
	KindNumber  = "number"
	KindDate    = "date"
	KindTime    = "time"
	KindVersion = "version"
	KindID      = "id"
	KindAddress = "address"
	KindCode    = "code"
	KindQuote   = "quote"
)

// Detail is one checkable detail of a reply: the text as the reply wrote
// it, and what kind it is.
type Detail struct {
	Text string
	Kind string
}

// Source is one thing the conversation read or was given: where it came
// from, and its text.
type Source struct {
	Label string
	Text  string
	// Kinds, when set, are the only kinds of detail looked up in this
	// source; none means every kind. A clock stamp gives dates and times,
	// and a figure that only matches its minute or day was not read there.
	Kinds []string
}

// gives is whether s is a source for a detail of kind.
func (s Source) gives(kind string) bool {
	if len(s.Kinds) == 0 {
		return true
	}
	for _, k := range s.Kinds {
		if k == kind {
			return true
		}
	}
	return false
}

// Trace is where one detail was found: the source's label and the line it is
// on. Found false is a detail in none of the sources.
type Trace struct {
	Detail
	Found bool
	Label string
	Line  string
}

// MaxDetails is the most details taken from one reply, in the order they
// appear: a reply with more is a table or a listing, and its first details
// say as much about where it came from as all of them.
const MaxDetails = 24

var (
	urlRE     = regexp.MustCompile(`https?://[^\s<>"'` + "`" + `\])]+`)
	codeRE    = regexp.MustCompile("`([^`\n]{3,160})`")
	quoteRE   = regexp.MustCompile(`["\x{201C}]([^"\x{201C}\x{201D}\n]{8,200})["\x{201D}]`)
	isoDateRE = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}\b`)
	monthRE   = regexp.MustCompile(`(?i)\b(jan|feb|mar|apr|may|jun|jul|aug|sep|sept|oct|nov|dec)[a-z]*\.?\s+(\d{1,2})(?:st|nd|rd|th)?\b`)
	timeRE    = regexp.MustCompile(`\b\d{1,2}:\d{2}(?::\d{2})?\b`)
	versionRE = regexp.MustCompile(`\bv?\d+\.\d+\.\d+(?:[-.][0-9A-Za-z]+)*\b`)
	uuidRE    = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	hexRE     = regexp.MustCompile(`(?i)\b[0-9a-f]{7,40}\b`)
	numberRE  = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?`)
	listNumRE = regexp.MustCompile(`(?m)^\s*\d+[.)]\s`)
	pathRE    = regexp.MustCompile(`(?:^|\s)((?:~|\.{1,2})?/[\w.\-/]+|[\w\-]+\.(?:go|js|py|ts|json|yaml|yml|toml|conf|cfg|ini|log|txt|md|sh|sql|csv|html|css|db|service))\b`)
)

// span is a detail found at [start, end) of the reply.
type span struct {
	start, end int
	d          Detail
}

// Details is the reply's checkable details, in the order they appear, at most
// MaxDetails, each once. Text already taken by a wider detail (a number
// inside a date, an address or a quoted phrase) is not taken again.
func Details(reply string) []Detail {
	var spans []span
	taken := make([]bool, len(reply)+1)
	claim := func(start, end int) bool {
		for i := start; i < end; i++ {
			if taken[i] {
				return false
			}
		}
		for i := start; i < end; i++ {
			taken[i] = true
		}
		return true
	}
	add := func(start, end int, kind string) {
		text := strings.TrimRight(reply[start:end], ".,;:!?")
		end = start + len(text)
		if strings.TrimSpace(text) == "" || !claim(start, end) {
			return
		}
		spans = append(spans, span{start, end, Detail{Text: text, Kind: kind}})
	}
	// Widest first, so what they hold is not taken apart.
	for _, m := range urlRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindAddress)
	}
	for _, m := range codeRE.FindAllStringSubmatchIndex(reply, -1) {
		if inner := reply[m[2]:m[3]]; codeIsDetail(inner) {
			add(m[2], m[3], KindCode)
		} else {
			claim(m[0], m[1])
		}
	}
	for _, m := range quoteRE.FindAllStringSubmatchIndex(reply, -1) {
		add(m[2], m[3], KindQuote)
	}
	for _, m := range pathRE.FindAllStringSubmatchIndex(reply, -1) {
		add(m[2], m[3], KindAddress)
	}
	for _, m := range uuidRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindID)
	}
	for _, m := range isoDateRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindDate)
	}
	for _, m := range monthRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindDate)
	}
	for _, m := range versionRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindVersion)
	}
	for _, m := range timeRE.FindAllStringIndex(reply, -1) {
		add(m[0], m[1], KindTime)
	}
	for _, m := range hexRE.FindAllStringIndex(reply, -1) {
		if s := reply[m[0]:m[1]]; strings.ContainsAny(s, "0123456789") && strings.ContainsAny(strings.ToLower(s), "abcdef") {
			add(m[0], m[1], KindID)
		}
	}
	// A list's own numbering is not a detail.
	for _, m := range listNumRE.FindAllStringIndex(reply, -1) {
		claim(m[0], m[1])
	}
	for _, m := range numberRE.FindAllStringIndex(reply, -1) {
		s := strings.TrimRight(reply[m[0]:m[1]], ",")
		end := m[0] + len(s)
		// Part of a word or a name ("H100", "x86", "Qwen3"): not a figure.
		if m[0] > 0 && isWordByte(reply[m[0]-1]) {
			continue
		}
		if end < len(reply) && isLetterByte(reply[end]) && !unitFollows(reply[end:]) {
			continue
		}
		if digits(s) < 2 && !strings.Contains(s, ".") {
			continue
		}
		add(m[0], end, KindNumber)
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start < spans[j].start })
	var out []Detail
	seen := map[string]bool{}
	for _, s := range spans {
		key := s.d.Kind + "\x00" + normalize(s.d.Text)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, s.d)
		if len(out) == MaxDetails {
			break
		}
	}
	return out
}

// codeIsDetail is whether a code span names something that could have come
// from what was read (a path, a file, an id, a version, a figure) rather
// than a word or a command the reply suggests on its own.
func codeIsDetail(s string) bool {
	if strings.ContainsAny(s, " \t") {
		return false
	}
	return strings.ContainsAny(s, "/0123456789") || pathRE.MatchString(" "+s)
}

// unitFollows is whether a unit is written straight after a figure ("16GB",
// "250ms", "3x"), which keeps the figure a figure.
func unitFollows(rest string) bool {
	i := 0
	for i < len(rest) && isLetterByte(rest[i]) {
		i++
	}
	switch strings.ToLower(rest[:i]) {
	case "b", "kb", "mb", "gb", "tb", "pb", "kib", "mib", "gib", "tib", "k", "m", "g", "t", "x",
		"ms", "s", "sec", "min", "h", "hr", "hrs", "d", "w", "px", "pt", "em", "rem",
		"st", "nd", "rd", "th", "mhz", "ghz", "kw", "v", "c", "f", "am", "pm":
		return true
	}
	return false
}

func isLetterByte(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }
func isWordByte(b byte) bool   { return isLetterByte(b) || b == '_' || b >= '0' && b <= '9' }

func digits(s string) int {
	n := 0
	for _, r := range s {
		if r >= '0' && r <= '9' {
			n++
		}
	}
	return n
}

// normalize is the form both sides are compared in: lower case, one space
// between words, and no thousands separators.
func normalize(s string) string {
	s = strings.ToLower(strings.Join(strings.Fields(s), " "))
	return thousandsRE.ReplaceAllString(s, "$1$2")
}

var thousandsRE = regexp.MustCompile(`(\d),(\d{3})`)

// Find looks each detail up in the sources, in order, and says where it was
// first found. A figure is found as itself and not as part of a longer one:
// 45 is not in 1450 or in 3.45.
func Find(details []Detail, sources []Source) []Trace {
	norm := make([]string, len(sources))
	for i, s := range sources {
		norm[i] = normalize(thousandsRE.ReplaceAllString(s.Text, "$1$2"))
		// Twice: "1,234,567" needs a second pass once its first comma goes.
		norm[i] = thousandsRE.ReplaceAllString(norm[i], "$1$2")
	}
	out := make([]Trace, 0, len(details))
	for _, d := range details {
		t := Trace{Detail: d}
		re := matcher(d)
		for i, s := range norm {
			if re == nil || !sources[i].gives(d.Kind) {
				continue
			}
			if loc := re.FindStringIndex(s); loc != nil {
				t.Found, t.Label, t.Line = true, sources[i].Label, lineAround(s, loc[0], loc[1])
				break
			}
		}
		out = append(out, t)
	}
	return out
}

// matcher is how a detail is looked for in normalized text.
func matcher(d Detail) *regexp.Regexp {
	text := normalize(d.Text)
	text = thousandsRE.ReplaceAllString(text, "$1$2")
	if text == "" {
		return nil
	}
	switch d.Kind {
	case KindNumber:
		return regexp.MustCompile(`(?:^|[^\d.])` + regexp.QuoteMeta(text) + `(?:$|[^\d.]|\.\D|\.$)`)
	case KindDate:
		if m := monthRE.FindStringSubmatch(d.Text); m != nil {
			month := strings.ToLower(m[1])[:3]
			day := strings.TrimLeft(m[2], "0")
			return regexp.MustCompile(`\b` + month + `[a-z]*\.?\s+0?` + day + `(?:st|nd|rd|th)?\b`)
		}
	case KindAddress:
		text = strings.TrimRight(text, "/")
	}
	return regexp.MustCompile(`(?:^|\W)` + regexp.QuoteMeta(text) + `(?:$|\W)`)
}

// lineAround is the text around [start, end), up to a line's length either
// side: the sources are compared with their line breaks folded to spaces.
func lineAround(s string, start, end int) string {
	from := strings.LastIndexByte(s[:start], '\n') + 1
	to := len(s)
	if i := strings.IndexByte(s[end:], '\n'); i >= 0 {
		to = end + i
	}
	const room = 90
	if start-from > room {
		from = start - room
	}
	if to-end > room {
		to = end + room
	}
	for from > 0 && !utf8.RuneStart(s[from]) {
		from--
	}
	for to < len(s) && !utf8.RuneStart(s[to]) {
		to++
	}
	return strings.TrimSpace(s[from:to])
}
