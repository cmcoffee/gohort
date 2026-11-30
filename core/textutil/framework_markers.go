package textutil

import (
	"regexp"
	"strings"
)

// Text that came from outside the deployment (a channel message, a fetched
// page, a tool's result) reaches the model in the same message as the
// framework's own notes, and those notes are fixed strings: "[CHANNEL
// CONTEXT: ...]", "[AUTOMATED FRAMEWORK NOTE: ...]", "[BACKGROUND TASK
// FINISHED]", the <gohort-meta> element. Written by a sender, any of them is
// a second framework-shaped note in the turn that the model cannot tell from
// the real one, and a few are matched in code as well.

// frameworkMarkerRe matches what a model reads as one of the framework's
// bracketed markers: an opening bracket, two or more upper-case words, and
// the bracket's close or a colon. Every framework marker has that shape. One
// word is left alone ("[REDACTED]", "[PDF]"), and so is lower or mixed case,
// which is ordinary writing.
var frameworkMarkerRe = regexp.MustCompile(`\[[ \t]*([A-Z][A-Z0-9]+(?:[ _-]+[A-Z][A-Z0-9]*)+)[ \t]*(\]|:)`)

// DefuseMarkers rewrites framework markers inside outside text so they read
// as quoted, not as the framework speaking: a <gohort-meta> tag loses its
// markup, a bracketed upper-case marker becomes "(quoted marker: NAME)", and
// an untrusted fence's BEGIN/END line is defused as UntrustedFence does.
// The words stay, so nothing the sender wrote is hidden from the reader.
// A markdown link whose text is upper case ("[READ MORE](url)") is left
// alone. A fast no-op on text with none of them.
func DefuseMarkers(s string) string {
	s = NeutralizeMeta(s)
	s = fenceMarkerRe.ReplaceAllString(s, "[quoted marker: $1 untrusted]")
	if !strings.Contains(s, "[") {
		return s
	}
	idx := frameworkMarkerRe.FindAllStringSubmatchIndex(s, -1)
	if len(idx) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 16*len(idx))
	last := 0
	for _, m := range idx {
		end := m[1]
		closer := s[m[4]:m[5]]
		// A link's text: "[READ MORE](https://...)" is markdown, not a marker.
		if closer == "]" && end < len(s) && s[end] == '(' {
			continue
		}
		b.WriteString(s[last:m[0]])
		b.WriteString("(quoted marker: ")
		b.WriteString(s[m[2]:m[3]])
		b.WriteString(")")
		if closer == ":" {
			b.WriteString(":")
		}
		last = end
	}
	b.WriteString(s[last:])
	return b.String()
}

// OneLineName is a name someone else chose (a sender's display name, a
// participant, a conversation's title) as framework text may carry it: on
// one line, without the brackets, angle brackets, quotes or backticks a
// marker or a closed quote is made of, without meta tags, and at most max
// runes. "" when nothing is left.
func OneLineName(name string, max int) string {
	name = strings.Map(func(r rune) rune {
		switch r {
		case '[', ']', '<', '>', '"', '`':
			return -1
		}
		return r
	}, NeutralizeMeta(name))
	name = strings.Join(strings.Fields(name), " ")
	if r := []rune(name); max > 0 && len(r) > max {
		name = strings.TrimSpace(string(r[:max]))
	}
	return name
}
