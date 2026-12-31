package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A turn saves each tool call on the message written after it, and the model
// is shown them in that order. Live, the calls hang under the text before
// them. A reload put them on their own message, under text written after
// them, so every round's calls showed one message late. They now go back to
// the model's message before them in the same turn, and stay on their own
// message where there is none: the turn's first, one after the person, one
// after a finished reply (the stats it carries end a turn, and the next
// message is another run's) or after a report.
func TestSavedToolCallsReplayUnderTheTextThatMadeThem(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	var fns []string
	for _, name := range []string{"applyPersistedToolCalls", "savedCallsGoBack", "persistedToolEntries"} {
		fns = append(fns, runtimeFunc(t, src, name))
	}
	harness := `
var msgEls = {};
function toolHostFor(m) { return m.bubble; }
function toolArgsSummary() { return ''; }
function attachAgentToolToggle(host) {}
` + strings.Join(fns, "\n") + `
// The session replay's order: each message drawn, then its calls placed with
// the one drawn before it.
function replay(msgs) {
  var prev = null, prevMid = '';
  msgs.forEach(function(m, i) {
    var mid = 'm' + i;
    msgEls[mid] = {bubble: {name: mid}};
    if (m.role === 'user') { prev = m; prevMid = mid; return; }
    applyPersistedToolCalls(mid, m, savedCallsGoBack(prev, m) ? prevMid : '');
    prev = m; prevMid = mid;
  });
  var out = {};
  Object.keys(msgEls).forEach(function(k) {
    var b = msgEls[k].bubble;
    out[k] = (b.tools || []).map(function(e) { return e.name; }).join(',');
  });
  return out;
}
function call(n) { return {name: n}; }
var got = replay([
  {role: 'user', content: 'go'},
  {role: 'assistant', content: 'one', tool_calls: [call('before_any_text')]},
  {role: 'assistant', content: 'two', tool_calls: [call('after_one')]},
  {role: 'assistant', content: 'done', usage: {input_tokens: 1}, tool_calls: [call('after_two')]},
  {role: 'assistant', content: 'a scheduled report', tool_calls: [call('the_reports_own')]},
  {role: 'assistant', content: 'from elsewhere', report_from: 'a watcher', tool_calls: [call('x')]},
  {role: 'assistant', content: 'next', tool_calls: [call('after_report')]},
  {role: 'user', content: 'again'},
  {role: 'assistant', content: '', tool_calls: [call('blank_first')]},
  {role: 'assistant', content: 'after blank', tool_calls: [call('after_blank')]},
]);
console.log(JSON.stringify(got));
`
	tmp := filepath.Join(t.TempDir(), "replay_calls.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, out)
	}
	want := map[string]string{
		"m1": "before_any_text,after_one", // its own first calls, then the round its text made
		"m2": "after_two",                 // the calls made before the final reply
		"m3": "",                          // a finished reply passes nothing back
		"m4": "the_reports_own",           // after a finished reply: another run's
		"m5": "x",                         // a report's calls are its own
		"m6": "after_report",              // and it passes nothing back
		"m8": "blank_first",               // after the person: its own
		"m9": "after_blank",               // a message with no text passes nothing back
	}
	got := strings.TrimSpace(string(out))
	for mid, calls := range want {
		needle := `"` + mid + `":"` + calls + `"`
		if !strings.Contains(got, needle) {
			t.Errorf("%s should carry %q: %s", mid, calls, got)
		}
	}
}

// Both replays of a saved conversation place the calls with the message
// before, and only through savedCallsGoBack.
func TestBothReplaysPlaceSavedCallsTheSameWay(t *testing.T) {
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	if n := strings.Count(src, "applyPersistedToolCalls(mid, m, savedCallsGoBack("); n != 2 {
		t.Errorf("%d replays pass the message before; want 2 (the context replay and the session replay)", n)
	}
	// A hidden answer is the person's, and a card stands between: either
	// starts what follows afresh.
	for _, want := range []string{
		"if (m.role === 'user') prevSaved = null;",
		"if (drawn) { prevSaved = null;",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("the session replay no longer resets at %q", want)
		}
	}
	if strings.Contains(src, "ctxHost.tools") {
		t.Error("the context replay places calls by itself again")
	}
}
