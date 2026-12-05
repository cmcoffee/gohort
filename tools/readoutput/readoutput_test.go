package readoutput

import (
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// The overflow reader finishes reading a result that was too big to return.
// Before it, a capped reply from a sub-agent, a delegated run or an API call
// ended in "[truncated]" and the rest was simply gone: the agent could see
// something was missing and had no move but to ask for the work again.
func TestReadOutputFinishesATruncatedResult(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 400; i++ {
		b.WriteString("finding line ")
		b.WriteString(strings.Repeat("x", i%30))
		b.WriteString("\n")
	}
	full := strings.TrimSpace(b.String())

	// What an overflowing tool now does with its result.
	reply := SpillOutput(full, 2000, "read_output")
	if !strings.Contains(reply, "output_id=") {
		t.Fatalf("an overflowing reply must name the capture:\n%s", reply[len(reply)-200:])
	}
	id := reply[strings.Index(reply, `output_id="`)+11:]
	id = id[:strings.Index(id, `"`)]

	tool := new(ReadOutputTool)
	if !tool.IsFrameworkTool() {
		t.Error("the reader is round-shape plumbing, not a grantable capability")
	}

	// Reading on by offset.
	next := strings.Index(reply, "offset=") + len("offset=")
	off := 0
	for _, c := range reply[next:] {
		if c < '0' || c > '9' {
			break
		}
		off = off*10 + int(c-'0')
	}
	page, err := tool.Run(map[string]any{"output_id": id, "offset": float64(off), "max_chars": float64(2000)})
	if err != nil || strings.TrimSpace(page) == "" {
		t.Fatalf("paging on: %v %q", err, page)
	}

	// Finding one thing without paging to it.
	hits, err := tool.Run(map[string]any{"output_id": id, "grep": "finding line xxxxx$"})
	if err != nil || !strings.Contains(hits, "lines match") {
		t.Fatalf("grep: %v %q", err, hits)
	}

	// The two ways it can be called wrong, each answered usefully.
	if _, err := tool.Run(map[string]any{}); err == nil {
		t.Error("a missing output_id must say where the id comes from")
	}
	if _, err := tool.Run(map[string]any{"output_id": "nope"}); err == nil {
		t.Error("an unknown id must be an error the agent can act on")
	}
}

// The tool takes the search options as an agent passes them: booleans,
// strings, and times in the forms search_bundle reads, and says which one it
// could not read.
func TestReadOutputTakesTheSearchOptions(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 50; i++ {
		b.WriteString("2026-12-03 10:00:")
		b.WriteString([]string{"0", "1", "2", "3", "4"}[i/10])
		b.WriteString([]string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9"}[i%10])
		if i%10 == 3 {
			b.WriteString(" ERROR timeout talking to db-7\n")
		} else {
			b.WriteString(" INFO request served in 12ms\n")
		}
	}
	reply := SpillOutput(b.String(), 300, "read_output")
	id := reply[strings.Index(reply, `output_id="`)+11:]
	id = id[:strings.Index(id, `"`)]
	tool := new(ReadOutputTool)

	out, err := tool.Run(map[string]any{"output_id": id, "group": true})
	if err != nil || !strings.Contains(out, "in 2 shape(s)") {
		t.Errorf("group: %v\n%s", err, out)
	}
	out, err = tool.Run(map[string]any{"output_id": id, "grep": "error", "count": true, "since": "2026-12-03 10:00:20"})
	if err != nil || !strings.HasPrefix(out, `3 of 51 lines match "error"`) {
		t.Errorf("count in a window: %v %q", err, out)
	}
	out, err = tool.Run(map[string]any{"output_id": id, "grep": "served", "exclude": "12ms", "count": true})
	if err != nil || !strings.HasPrefix(out, "no line") {
		t.Errorf("exclude: %v %q", err, out)
	}
	if _, err := tool.Run(map[string]any{"output_id": id, "grep": "x", "until": "last tuesday"}); err == nil || !strings.Contains(err.Error(), "until") {
		t.Errorf("an unreadable time should be named: %v", err)
	}
}
