// Sections: a register the agent names, inside the one notes document.
//
// See docs/design/working-notes-sections.md. An agent could already invent structure
// here — a heading is just text — but not update one part without rewriting all
// of it, because update_notes replaces the whole block. Rewriting a document to
// change one line is how a model drops the rest of it.
//
// So a section is a `## ` heading and nothing else: no separate storage, no
// separate cap, no separate prompt block. The document is still one string
// under one bound, which is what keeps sections COMPETING for the budget rather
// than adding to it.

package notes

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// section is one span of the document, heading line included.
//
// raw is the span VERBATIM. Nothing here reformats prose it did not write —
// splitting and re-joining an untouched document returns it byte for byte, and
// only the span being edited is rebuilt. A parser that tidies as it reads is a
// parser that loses things, and the thing it loses is the agent's own state.
type section struct {
	name string // as written, "" for text above the first heading
	raw  string
}

// splitSections cuts a document at its `## ` headings.
//
// Only `## `. A `#` is a document title and `###` is structure INSIDE a
// section: a model writing sub-headings under its own register must not find
// them silently promoted to registers of their own. Headings inside a fenced
// code block are text — the agent's notes are where it parks shell and markdown
// samples, and a fence full of `## comments` should not shatter the document.
func splitSections(text string) []section {
	if text == "" {
		return nil
	}
	var out []section
	var cur section
	fenced := false
	started := false
	for _, line := range strings.SplitAfter(text, "\n") {
		bare := strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(bare)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			fenced = !fenced
		}
		if !fenced && isSectionHeading(bare) {
			if started {
				out = append(out, cur)
			}
			cur = section{name: headingName(bare), raw: line}
			started = true
			continue
		}
		if !started {
			cur = section{}
			started = true
		}
		cur.raw += line
	}
	if started {
		out = append(out, cur)
	}
	return out
}

// joinSections is the exact inverse of splitSections: concatenation, no
// reformatting. join(split(x)) == x for every document, which is the property
// worth a test.
func joinSections(secs []section) string {
	var b strings.Builder
	for _, s := range secs {
		b.WriteString(s.raw)
	}
	return b.String()
}

func isSectionHeading(line string) bool { return strings.HasPrefix(line, "## ") }

func headingName(line string) string {
	return strings.TrimSpace(strings.TrimPrefix(line, "##"))
}

// sectionKey normalizes a name for MATCHING, never for storage.
//
// A model that writes "In Flight" one turn and "in flight" the next would
// otherwise keep two copies of one register, and they will disagree — the whole
// point of a named slot is that writing it twice lands in the same place. The
// name is stored exactly as first written.
func sectionKey(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), " "))
}

// UntitledSection names the text above a document's first heading, as
// SectionSizes reports it and as a section write addresses it.
const UntitledSection = "(untitled)"

// ApplyNoteSection replaces one section of a notes document and returns the
// whole document back.
//
//   - a section that does not exist is created, appended at the end
//   - an existing one is replaced IN PLACE, keeping its heading as first written
//   - an empty body removes it; removing one that was never there changes nothing
//   - UntitledSection is the text above the first heading, which has no
//     heading to address it by: the size an over-limit refusal names, and
//     before this, out of reach of a section write
//
// Order is stable on purpose. A block that reshuffles itself every turn cannot be
// read as a diff, and it breaks the prompt prefix for no reason at all.
func ApplyNoteSection(text, name, body string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return text, fmt.Errorf("name the section to update, or pass text alone to rewrite the whole block")
	}
	if strings.ContainsAny(name, "\r\n") {
		return text, fmt.Errorf("a section name is one line")
	}
	body = strings.Trim(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	key := sectionKey(name)
	secs := splitSections(text)
	if key == UntitledSection {
		if len(secs) > 0 && secs[0].name == "" {
			secs = secs[1:]
		}
		rest := tidy(joinSections(secs))
		if body == "" {
			return rest, nil
		}
		if rest == "" {
			return body + "\n", nil
		}
		return body + "\n\n" + rest, nil
	}

	for i, s := range secs {
		if s.name == "" || sectionKey(s.name) != key {
			continue
		}
		if body == "" {
			secs = append(secs[:i], secs[i+1:]...)
			return tidy(joinSections(secs)), nil
		}
		// The heading is kept as it was written, not as it was addressed: the
		// agent named an existing register, it did not rename it.
		secs[i].raw = "## " + s.name + "\n" + body + "\n\n"
		return tidy(joinSections(secs)), nil
	}
	if body == "" {
		return tidy(text), nil // removing what was never there
	}
	joined := tidy(joinSections(secs))
	if joined != "" {
		joined += "\n\n"
	}
	return joined + "## " + name + "\n" + body + "\n", nil
}

// tidy trims the document's trailing blank lines to one newline, so an edit in
// the middle does not leave the end growing.
func tidy(text string) string {
	text = strings.TrimRight(text, "\n")
	if text == "" {
		return ""
	}
	return text + "\n"
}

// SectionSize is one register and what it costs, biggest first.
//
// The same measurement the over-cap refusal quotes at the agent, served to the
// owner's panel — so the person trimming the block and the model trimming it
// are reading the same number. A second count computed in the browser would
// disagree the first time a heading appeared inside a code fence.
type SectionSize struct {
	Name  string `json:"name"` // "(untitled)" for the text above the first heading
	Runes int    `json:"runes"`
}

// SectionSizes measures each section of a document, largest first.
func SectionSizes(text string) []SectionSize {
	var out []SectionSize
	for _, s := range splitSections(text) {
		name := s.name
		if name == "" {
			name = UntitledSection
		}
		out = append(out, SectionSize{Name: name, Runes: len([]rune(s.raw))})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Runes > out[j].Runes })
	return out
}

// OverCapAdvice names the biggest sections of a document, for the message an
// over-cap write gets back.
//
// The refusal is where a model decides what to do next, so it carries the one
// fact that makes the decision possible: which register is actually costing.
// Both the tool and the HTTP surface use this, so they cannot word the same
// refusal two ways.
func OverCapAdvice(text string) string {
	rows := SectionSizes(text)
	if len(rows) < 2 {
		return "" // one section is not a choice; there is nothing to name
	}
	if len(rows) > 3 {
		rows = rows[:3]
	}
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, fmt.Sprintf("%q (%d)", r.Name, r.Runes))
	}
	return "Largest sections: " + strings.Join(parts, ", ") + "."
}

// ledgerMinItems is how many items a section must list before it reads as a
// ledger: fewer is a short list that belongs in notes.
const ledgerMinItems = 8

// ledgerBulletRE is a list item's marker: a bullet or a number with a stop.
var ledgerBulletRE = regexp.MustCompile(`^\s*(?:[-*+•]|\d+[.)])\s+`)

// ledgerIDRE finds what may name one thing: a hex or numeric run of six or
// more (490a7b72, 1735412), a kind and a number (post:11, user/42) or a
// numbered ref (#4021). ledgerItem keeps only a match holding a digit, so a
// word spelled in hex letters ("decade") is not an id, and a date or a count
// (2026-12-28, 3 tries) matches nothing: a dated log or a list of rules is
// not read as a ledger.
var ledgerIDRE = regexp.MustCompile(`(?i)\b[0-9a-f]{6,}\b|\b[a-z]+[:#/][a-z_]*\d|#\d{2,}`)

// ledgerItem reports whether a list item names one thing by id.
func ledgerItem(piece string) bool {
	for _, m := range ledgerIDRE.FindAllString(piece, -1) {
		if strings.IndexAny(m, "0123456789") >= 0 {
			return true
		}
	}
	return false
}

// LedgerCopy is a section of next named for one of lists that is new in next
// or longer than it was in current: notes taking on what that list holds.
// The names match apart from case, a space or - reading as _, so a section
// "ENGAGED" names the list engaged. A section already there may stay as it
// is, shrink or go; only growing it counts.
//
// Unlike LedgerSection, this is no guess at a shape: a section named for a
// list the ledger already keeps is a second copy of it whatever its size,
// and a copy kept in notes is read whole every run and drifts from the list.
func LedgerCopy(current, next string, lists []LedgerList) (string, LedgerList, bool) {
	if len(lists) == 0 {
		return "", LedgerList{}, false
	}
	byName := make(map[string]LedgerList, len(lists))
	for _, l := range lists {
		byName[l.Name] = l
	}
	// Measured trimmed: a section that gains only the line break before the
	// next heading has not grown.
	size := func(s section) int { return len([]rune(strings.TrimSpace(s.raw))) }
	was := make(map[string]int)
	for _, s := range splitSections(current) {
		was[sectionKey(s.name)] = size(s)
	}
	for _, s := range splitSections(next) {
		if s.name == "" {
			continue
		}
		name := strings.NewReplacer(" ", "_", "-", "_").Replace(sectionKey(s.name))
		l, ok := byName[name]
		if !ok {
			l, ok = byName[strings.ReplaceAll(name, "_", "-")]
		}
		if ok && size(s) > was[sectionKey(s.name)] {
			return s.name, l, true
		}
	}
	return "", LedgerList{}, false
}

// LedgerSection is the largest section of text when it is a list of items
// named by id (a ledger of things handled or to skip), and whether it is.
//
// Detected by shape, not judged: at least ledgerMinItems items, a line or a
// comma- or semicolon-separated piece each, and half or more of them carrying
// an id. A notes write refused over the limit names it, so the agent moves the
// list to where lists of that kind are looked up by key instead of read whole.
func LedgerSection(text string) (string, bool) {
	secs := splitSections(text)
	if len(secs) == 0 {
		return "", false
	}
	sort.SliceStable(secs, func(i, j int) bool { return len([]rune(secs[i].raw)) > len([]rune(secs[j].raw)) })
	top := secs[0]
	body := top.raw
	if top.name != "" {
		if i := strings.Index(body, "\n"); i >= 0 {
			body = body[i+1:]
		} else {
			body = ""
		}
	}
	items, ids := 0, 0
	for _, line := range strings.Split(body, "\n") {
		for _, piece := range strings.FieldsFunc(line, func(r rune) bool { return r == ',' || r == ';' }) {
			piece = strings.TrimSpace(ledgerBulletRE.ReplaceAllString(piece, ""))
			if piece == "" {
				continue
			}
			items++
			if ledgerItem(piece) {
				ids++
			}
		}
	}
	if items < ledgerMinItems || ids*2 < items {
		return "", false
	}
	name := top.name
	if name == "" {
		name = UntitledSection
	}
	return name, true
}
