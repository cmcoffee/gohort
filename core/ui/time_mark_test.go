package ui

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/textutil"
)

// preludeFunc cuts one top-level function of the runtime prelude out of the
// file (its functions sit two spaces in), so a test can run the real code
// under node.
func preludeFunc(t *testing.T, src, name string) string {
	t.Helper()
	i := strings.Index(src, "  function "+name+"(")
	if i < 0 {
		t.Fatalf("%s is gone from the runtime", name)
	}
	end := strings.Index(src[i:], "\n  }\n")
	if end < 0 {
		t.Fatalf("could not bound %s", name)
	}
	return src[i : i+end+len("\n  }")]
}

func runNode(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("node", "-e", script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// The browser writes a duration exactly as the server does, so a time a page
// ticks and a time it was sent never read differently side by side.
func TestTheBrowserWritesElapsedAsTheServerDoes(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	var secs []int
	for s := 0; s < 4000; s += 7 {
		secs = append(secs, s)
	}
	secs = append(secs, 59, 60, 61, 3599, 3600, 3661, 86399, 90061)
	in, _ := json.Marshal(secs)
	got := runNode(t, preludeFunc(t, src, "uiFmtElapsed")+`
console.log(JSON.stringify(`+string(in)+`.map(uiFmtElapsed)));`)
	var out []string
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("output %q: %v", got, err)
	}
	for i, s := range secs {
		if want := textutil.Elapsed(time.Duration(s) * time.Second); out[i] != want {
			t.Errorf("%ds: the browser writes %q, the server %q", s, out[i], want)
		}
	}
}

// The time mark: running, a spinner and the time since it started; finished,
// how long it took and when, with no seconds in the "ago" (a count ticking on
// finished work reads as work still running); no start, or Go's zero time,
// nothing at all rather than a nonsense count.
func TestTheTimeMarkSaysHowLongAndNeverNonsense(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	var fns []string
	for _, name := range []string{"el", "uiFmtElapsed", "timeOf", "timeAgo", "setTimeText", "paintTime", "tickTimes", "uiTimeMark"} {
		fns = append(fns, preludeFunc(t, src, name))
	}
	harness := `
var LOADING_FRAMES = '\u280b\u2819\u2839\u2838\u283c\u2834\u2826\u2827\u2807\u280f';
var timeTicker = null, intervals = 0;
function safeURL(u) { return u; }
function setInterval() { intervals++; return 1; }
function clearInterval() {}
var window = {};
function node(tag) {
  return {tag: tag, className: '', children: [], attrs: {},
    appendChild: function(c) { this.children.push(c); return c; },
    setAttribute: function(k, v) { this.attrs[k] = v; },
    addEventListener: function() {},
    get textContent() { return this.children.map(function(c) { return c.nodeValue != null ? c.nodeValue : c.textContent; }).join(''); },
    set textContent(v) { this.children = [{nodeValue: String(v)}]; }};
}
var document = {
  createElement: node,
  createTextNode: function(v) { return {nodeValue: String(v)}; },
  querySelectorAll: function() { return []; },
};
` + strings.Join(fns, "\n") + `
var now = Date.now();
var running = uiTimeMark(new Date(now - 190000).toISOString());
var done = uiTimeMark(now - 15 * 60000 - 190000, now - 15 * 60000);
var fresh = uiTimeMark(now - 41000, now - 5000);
var none = uiTimeMark('');
var zero = uiTimeMark('0001-01-01T00:00:00Z');
console.log(JSON.stringify({
  running: running.textContent, runningClass: running.className,
  done: done.textContent, doneClass: done.className, title: done.title,
  fresh: fresh.textContent, none: none.textContent, zero: zero.textContent,
  ticker: intervals,
}));`
	var got struct {
		Running, RunningClass, Done, DoneClass, Title, Fresh, None, Zero string
		Ticker                                                           int
	}
	if err := json.Unmarshal([]byte(runNode(t, harness)), &got); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(got.Running, "3m10s") || !strings.ContainsAny(got.Running[:3], "\u280b\u2819\u2839\u2838\u283c\u2834\u2826\u2827\u2807\u280f") {
		t.Errorf("running work shows a spinner and how long it has run: %q", got.Running)
	}
	if !strings.Contains(got.RunningClass, "running") || !strings.Contains(got.DoneClass, "done") {
		t.Errorf("classes: %q, %q", got.RunningClass, got.DoneClass)
	}
	if got.Done != "took 3m10s \u00b7 15m ago" {
		t.Errorf("finished work says how long and when: %q", got.Done)
	}
	if got.Fresh != "took 36s \u00b7 just now" {
		t.Errorf("work that just ended has no ticking seconds in its ago: %q", got.Fresh)
	}
	if !strings.HasPrefix(got.Title, "Started ") || !strings.Contains(got.Title, ", ended ") {
		t.Errorf("hover gives the clock times: %q", got.Title)
	}
	if got.None != "" || got.Zero != "" {
		t.Errorf("work that does not say when it started shows no time: %q, %q", got.None, got.Zero)
	}
	if got.Ticker != 1 {
		t.Errorf("one shared ticker for every mark on the page, got %d", got.Ticker)
	}
}

// Where the time sits: a cell of its own in a table, before the status on a
// live row, and never cut. A time inside a status sentence was the end the
// fade took, which is what this replaced.
func TestTheTimeIsItsOwnMarkBeforeTheStatus(t *testing.T) {
	basics := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(basics, "col.type === 'time'")
	if i < 0 || !strings.Contains(basics[i:i+600], "uiTimeMark(v, col.end ? lookup(rec, col.end) : null)") {
		t.Error("a time column draws the mark from its start and End fields")
	}
	cell := cssRule(t, ".ui-table-cell.ui-table-time")
	for _, want := range []string{"flex: 0 0 auto", "animation: none", "mask-image: none"} {
		if !strings.Contains(cell, want) {
			t.Errorf("the time cell must not shrink or fade: missing %q in %q", want, cell)
		}
	}
	mark := cssRule(t, "\n.ui-time") // the mark's own rule, not a surface's placing of it
	if !strings.Contains(mark, "white-space: nowrap") || !strings.Contains(mark, "flex: 0 0 auto") {
		t.Errorf("the mark keeps whole: %q", mark)
	}
	live := readRuntimeFile(t, "99_epilogue.js")
	// Drawn for running work that says when it started, and before the
	// status: queued work has not started, and has no time.
	at := strings.Index(live, "if (it.started && !it.queued) row.appendChild(uiTimeMark(it.started, it.ended));")
	status := strings.Index(live, "class: 'ui-live-status'")
	if at < 0 || status < 0 || at > status {
		t.Error("a live row draws its time, for running work that says when it started, before its status")
	}
	if !strings.Contains(cssRule(t, ".ui-live-item > .ui-time"), "margin-left: auto") {
		t.Error("the time takes the push to the right edge, and the status follows it")
	}
}
