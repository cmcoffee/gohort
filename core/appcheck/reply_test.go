package appcheck

import (
	"strings"
	"testing"
)

// A script's reply is found among what else it printed: warnings before it
// (a newer Python deprecating something), progress lines, a warning after
// it, pretty-printed or on one line, an object or an array. Output with no
// JSON at its end or start is not a reply.
func TestTheReplyIsFoundAmongWhatElseAScriptPrinted(t *testing.T) {
	warn := "news.py:193: DeprecationWarning: datetime.datetime.utcnow() is deprecated\n  now = datetime.utcnow()"
	for _, c := range []struct {
		name, out, reply, extra string
		ok                      bool
	}{
		{"whole", `{"a":1}`, `{"a":1}`, "", true},
		{"array", "  [1,2]\n", "[1,2]", "", true},
		{"warnings first", warn + "\n" + `{"items":[1]}`, `{"items":[1]}`, warn, true},
		{"pretty", "starting\n{\n  \"a\": [\n    1\n  ]\n}", "{\n  \"a\": [\n    1\n  ]\n}", "starting", true},
		{"array after a line", "fetched 3\n[{\"x\":1}]", `[{"x":1}]`, "fetched 3", true},
		{"warning after", `{"a":1}` + "\nsys:1: ResourceWarning: unclosed file", `{"a":1}`, "sys:1: ResourceWarning: unclosed file", true},
		{"no json", "Traceback (most recent call last):\n  boom", "Traceback (most recent call last):\n  boom", "", false},
		{"broken json", `{"a":`, `{"a":`, "", false},
		{"empty", "  ", "", "", false},
	} {
		reply, extra, ok := ScriptReply(c.out)
		if reply != c.reply || extra != c.extra || ok != c.ok {
			t.Errorf("%s: got (%q, %q, %v), want (%q, %q, %v)", c.name, reply, extra, ok, c.reply, c.extra, c.ok)
		}
	}
}

// What a script printed in place of its reply is said where it went wrong:
// nothing; the break in JSON it began, with the text before it, past a
// warning line and deep in a long output, NaN named as the cause it is;
// else how the output begins.
func TestNoReplyDetail(t *testing.T) {
	if got := NoReplyDetail("  \n"); got != "it printed nothing" {
		t.Errorf("empty: %q", got)
	}
	long := `[` + strings.Repeat(`{"name": "ok", "score": 1}, `, 50) + `{"name": "bad row", "score": NaN}]`
	got := NoReplyDetail("DeprecationWarning: utcnow\n" + long)
	if !strings.Contains(got, `"bad row", "score": <<HERE>> NaN}]`) || !strings.Contains(got, "allow_nan=False") || !strings.HasPrefix(got, "its JSON breaks at character") {
		t.Errorf("a NaN deep in the reply: %q", got)
	}
	got = NoReplyDetail(`{"a": 1,, "b": 2}`)
	if !strings.Contains(got, `{"a": 1, <<HERE>> , "b": 2}`) || strings.Contains(got, "allow_nan") {
		t.Errorf("a stray comma: %q", got)
	}
	// The sandbox's notices open with a bracket and are not JSON: said whole.
	timeout := "[TIMED OUT after 1m30s: command killed. It made no gohort call (fetch_via, fetch_url, log) in that time, so it never reached its service.]"
	if got = NoReplyDetail(timeout); got != "it printed: "+timeout {
		t.Errorf("a timeout notice: %q", got)
	}
	got = NoReplyDetail("Traceback (most recent call last):\n  KeyError: 'score'")
	if got != "it printed: Traceback (most recent call last):\n  KeyError: 'score'" {
		t.Errorf("no JSON begun: %q", got)
	}
}
