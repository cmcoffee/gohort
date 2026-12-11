package appcheck

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/cmcoffee/gohort/core/textutil"
)

// ScriptReply is the JSON value a script printed as its reply, and what it
// printed besides. The sandbox hands back a script's output and its error
// stream together, so lines the script did not mean as its reply land in the
// same text: a warning Python wrote (a newer interpreter deprecating
// datetime.utcnow), a progress line. Taken whole, those made a working data
// source read as broken JSON and its page fail to load.
//
// The reply is the whole output when that is one JSON value; else the
// shortest tail of whole lines that parses as an object or an array (the
// usual case: a warning is written as it happens, the reply when the script
// ends); else the shortest head of lines that does (a warning written at
// exit). extra is the rest, trimmed, for the log. ok is false when no such
// value is there, and reply is then the output as it was, for the error.
func ScriptReply(out string) (reply, extra string, ok bool) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" {
		return "", "", false
	}
	if json.Valid([]byte(trimmed)) {
		return trimmed, "", true
	}
	lines := strings.Split(trimmed, "\n")
	opens := func(l string) bool {
		l = strings.TrimSpace(l)
		return strings.HasPrefix(l, "{") || strings.HasPrefix(l, "[")
	}
	for i := len(lines) - 1; i > 0; i-- {
		if !opens(lines[i]) {
			continue
		}
		if tail := strings.TrimSpace(strings.Join(lines[i:], "\n")); json.Valid([]byte(tail)) {
			return tail, strings.TrimSpace(strings.Join(lines[:i], "\n")), true
		}
	}
	if opens(lines[0]) {
		for i := 1; i < len(lines); i++ {
			if head := strings.TrimSpace(strings.Join(lines[:i], "\n")); json.Valid([]byte(head)) {
				return head, strings.TrimSpace(strings.Join(lines[i:], "\n")), true
			}
		}
	}
	return trimmed, "", false
}

// NoReplyDetail says, for a script's owner, what it printed where
// ScriptReply found no JSON value: nothing; else where the JSON it began
// breaks, with the text around the break, since one bad value in one
// record sinks the whole reply and the start of a long output would not
// show it; else how its output begins. A line that opens with a bracket
// but not with JSON (the sandbox's "[TIMED OUT after ...]" and
// "[exit: ...]" notices) is said whole, not as a JSON that broke at once.
func NoReplyDetail(out string) string {
	out = strings.TrimSpace(out)
	if out == "" {
		return "it printed nothing"
	}
	from := -1
	for i, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); opensJSON(l) {
			from = i
			break
		}
	}
	if from >= 0 {
		body := strings.TrimSpace(strings.Join(strings.Split(out, "\n")[from:], "\n"))
		var v any
		if se, ok := json.Unmarshal([]byte(body), &v).(*json.SyntaxError); ok && se.Offset > 0 && int(se.Offset) <= len(body) {
			at := int(se.Offset) - 1
			start := at - 80
			if start < 0 {
				start = 0
			}
			for start > 0 && !utf8.RuneStart(body[start]) {
				start--
			}
			lead := ""
			if start > 0 {
				lead = "..."
			}
			msg := fmt.Sprintf("its JSON breaks at character %d of %d (%s), here: %s%s <<HERE>> %s",
				at, len(body), se.Error(), lead, strings.TrimRight(body[start:at], " \t\r\n"), textutil.Clip(body[at:], 60))
			if rest := body[at:]; strings.HasPrefix(rest, "NaN") || strings.HasPrefix(rest, "Infinity") || strings.HasPrefix(rest, "-Infinity") {
				msg += ". NaN and Infinity are not JSON: Python's json.dumps writes them for a number that is not one, usually a record with an empty or bad number; write None for it, or call json.dumps(..., allow_nan=False) so the script fails where the value is"
			}
			return msg
		}
	}
	return "it printed: " + textutil.Clip(out, 600)
}

// opensJSON is whether a line begins as a JSON object or array does: a
// bracket, then (past spaces) something a JSON value or a close can start
// with.
func opensJSON(l string) bool {
	if !strings.HasPrefix(l, "{") && !strings.HasPrefix(l, "[") {
		return false
	}
	rest := strings.TrimLeft(l[1:], " \t\r")
	return rest == "" || strings.ContainsRune(`"{[]}-0123456789tfn`, rune(rest[0]))
}
