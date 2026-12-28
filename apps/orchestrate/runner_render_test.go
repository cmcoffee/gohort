package orchestrate

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// Every cut that shortens a reply, a result or a note in this app lands
// between characters. A cut at a byte count split a multi-byte character and
// left half of it behind: a replacement glyph in the activity row, and a stray
// byte in what a judge or the worker was asked to read.
func TestTextCutsKeepWholeCharacters(t *testing.T) {
	text := strings.Repeat("café 東京 \U0001F3DA naïve ", 12)
	for n := 1; n < 90; n++ {
		for name, got := range map[string]string{
			"truncate":               truncate(text, n),
			"conflictJudgeExcerpt":   conflictJudgeExcerpt(strings.Repeat(text, 40)),
			"knowledgeSearchExcerpt": knowledgeSearchExcerpt(strings.Repeat(text, 40)),
			"excerptLine":            excerptLine(text, n),
			"clipRunes":              clipRunes(text, n),
			"truncateRunes":          truncateRunes(text, n),
			"scheduleAssistCut":      scheduleAssistCut(text, n),
			"cutForCheckin":          cutForCheckin(text, n),
		} {
			if !utf8.ValidString(got) {
				t.Fatalf("%s at %d split a character: %q", name, n, got)
			}
		}
	}
}
