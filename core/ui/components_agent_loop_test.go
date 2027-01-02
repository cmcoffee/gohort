package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// runtimeFunc cuts one top-level function of the agent loop panel's runtime
// out of the file, so a test can run the real code under node.
func runtimeFunc(t *testing.T, src, name string) string {
	t.Helper()
	i := strings.Index(src, "function "+name+"(")
	if i < 0 {
		t.Fatalf("%s is gone from the runtime", name)
	}
	end := strings.Index(src[i:], "\n    }")
	if end < 0 {
		t.Fatalf("could not bound %s", name)
	}
	return src[i : i+end+len("\n    }")]
}

// A bubble is never drawn as an empty card. The live case: a long reply held
// back beside a tool call had its text blanked, and its bubble stayed on
// screen for the tool pill it carried, as a blank card with a hover-only
// "1 tool" button. A shown bubble with no text now drops the body that draws
// the card (.ui-agent-msg-textless), whichever way it got there; a bubble
// with nothing at all is still hidden; and text arriving puts it back.
func TestABubbleIsNeverAnEmptyCard(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	var fns []string
	for _, name := range []string{"unmarkEmptyBubble", "markTextless", "markEmptyBubble", "agentMsgAttachmentBox"} {
		fns = append(fns, runtimeFunc(t, src, name))
	}

	harness := `
// A bubble just real enough: a class list, direct children by class, and the
// selectors the guard uses.
function classList() {
  var set = [];
  return {
    add: function() { for (var i = 0; i < arguments.length; i++) if (set.indexOf(arguments[i]) < 0) set.push(arguments[i]); },
    remove: function() { for (var i = 0; i < arguments.length; i++) { var at = set.indexOf(arguments[i]); if (at >= 0) set.splice(at, 1); } },
    toggle: function(c, on) { if (on) this.add(c); else this.remove(c); },
    contains: function(c) { return set.indexOf(c) >= 0; },
  };
}
function child(cls, text) { return {cls: cls, textContent: text || ''}; }
function bubble(children) {
  return {
    classList: classList(),
    children: children,
    appendChild: function(n) { var at = this.children.indexOf(n); if (at >= 0) this.children.splice(at, 1); this.children.push(n); },
    querySelector: function(sel) {
      var wanted = sel.split(',').map(function(s) { return s.trim().replace(':scope > .', ''); });
      for (var i = 0; i < this.children.length; i++) {
        if (wanted.indexOf(this.children[i].cls) >= 0) return this.children[i];
      }
      return null;
    },
  };
}
function el(tag, attrs) { return child(attrs['class'], ''); }
function is(b, cls) { return b.classList.contains(cls); }
` + strings.Join(fns, "\n") + `

// The live case: text blanked under a tool pill.
var body = child('ui-agent-msg-body', '');
var b = bubble([body, child('ui-agent-tools-panel')]);
markEmptyBubble({bubble: b});
if (is(b, 'ui-agent-msg-empty')) throw new Error('a bubble carrying a tool pill was hidden, and its pill with it');
if (!is(b, 'ui-agent-msg-textless')) throw new Error('a blanked bubble with a tool pill was left as an empty card');

// Text arrives: an ordinary bubble again.
body.textContent = 'Here is the answer.';
unmarkEmptyBubble({bubble: b});
if (is(b, 'ui-agent-msg-textless') || is(b, 'ui-agent-msg-empty')) throw new Error('a bubble with text kept a textless or empty mark');

// Nothing at all: hidden, as before.
var bare = bubble([child('ui-agent-msg-body', '   ')]);
markEmptyBubble({bubble: bare});
if (!is(bare, 'ui-agent-msg-empty')) throw new Error('a bubble with nothing in it was shown');

// A delivery before any text: shown, with no empty card above it.
var lazy = bubble([child('ui-agent-msg-body', '')]);
lazy.classList.add('ui-agent-msg-empty');
agentMsgAttachmentBox(lazy);
if (is(lazy, 'ui-agent-msg-empty')) throw new Error('a delivered attachment stayed hidden');
if (!is(lazy, 'ui-agent-msg-textless')) throw new Error('an attachment with no text was drawn under an empty card');

// A delivery into a bubble that has text is an ordinary bubble.
var said = bubble([child('ui-agent-msg-body', 'Here it is.')]);
agentMsgAttachmentBox(said);
if (is(said, 'ui-agent-msg-textless')) throw new Error('a bubble with text was drawn without its body');

console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "textless.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("a bubble can still be an empty card:\n%s", out)
	}

	// And the class has to mean something on screen: no body (the card),
	// the tools button in view.
	css, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range []string{
		".ui-agent-msg-textless > .ui-agent-msg-body { display: none; }",
		".ui-agent-msg-textless > .ui-agent-msg-actions { opacity: 1;",
	} {
		if !strings.Contains(string(css), rule) {
			t.Errorf("runtime.css is missing %q", rule)
		}
	}
}

// Pressing Send while typing keeps focus in the message box: on a phone a
// press that took it closed the keyboard, the panel sized to what the
// keyboard leaves grew, and Send moved out from under the finger before it
// lifted, so the tap now and then sent nothing. With the box not focused, a
// press is left as it is.
func TestPressingSendKeepsTheKeyboardUp(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	start := strings.Index(src, "    sendBtn.addEventListener('pointerdown', function(ev) {")
	end := strings.Index(src[start:], "    });\n    sendBtn.addEventListener('mousedown'")
	if start < 0 || end < 0 {
		t.Fatal("Send's press handling is gone")
	}
	block := src[start : start+end+len("    });\n")]
	block += src[start+end+len("    });\n") : start+end+len("    });\n")+strings.Index(src[start+end+len("    });\n"):], "    });\n")+len("    });\n")]
	harness := `
var handlers = {};
var sendBtn = {addEventListener: function(e, f) { handlers[e] = f; }};
var inputArea = {};
var document = {activeElement: null};
` + block + `
function press(kind) { var stopped = false; handlers[kind]({preventDefault: function() { stopped = true; }}); return stopped; }
var fail = 0;
document.activeElement = inputArea;
if (!press('pointerdown') || !press('mousedown')) { console.log('FAIL a press while typing takes the focus'); fail++; }
document.activeElement = null;
if (press('pointerdown') || press('mousedown')) { console.log('FAIL a press with the box not focused is changed'); fail++; }
if (!fail) console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "send_press.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("Send's press:\n%s", out)
	}
	if !strings.Contains(src, "onclick: function(){ sendMessage(); }}, [cfg.submit_label || 'Send']);") {
		t.Error("Send no longer sends on click")
	}
}

// The browser builds the chip line for a call replayed from history, and it
// follows the server's rule: a URL stays whole, a sentence is cut at 60, and
// a long array is cut at 60 even though its JSON has no spaces.
func TestReplayedToolChipKeepsAURLWhole(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "function toolArgsSummary(")
	if i < 0 {
		t.Fatal("toolArgsSummary is gone from the runtime")
	}
	const tail = "join(', ');\n  }"
	end := strings.Index(src[i:], tail)
	if end < 0 {
		t.Fatal("could not bound toolArgsSummary")
	}
	harness := src[i:i+end+len(tail)] + `
var url = 'https://www.example.com/post/0b9f6c2e-4d1a-4e8b-9c3f-7a2d5e8f1b4c';
var got = toolArgsSummary({url: url});
if (got !== 'url=' + JSON.stringify(url)) throw new Error('the URL was cut: ' + got);
got = toolArgsSummary({note: 'a long sentence a long sentence a long sentence a long sentence a long sentence'});
if (!/\.\.\."$/.test(got)) throw new Error('the sentence must still be cut: ' + got);
var arr = []; for (var n = 0; n < 40; n++) arr.push(n);
got = toolArgsSummary({ids: arr});
if (got.length > 'ids=""'.length + 63 + 10) throw new Error('an array must still be cut at 60: ' + got);
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "argsummary.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the replayed chip line cuts a URL:\n%s", out)
	}
}

// A thread's card poll stops when the thread is not found (deleted, or the
// browser now signed in as someone else): a page left open on it asked every
// six seconds for as long as it stayed open. Shown again, it asks once more,
// so a page signed back in as its owner picks the thread up. Any other failure keeps
// the six-second tick.
func TestTheCardPollStopsOnAThreadThatIsGone(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	poll := boundedRuntime(t, src, "function startReportPolling(", "\n    }\n")
	fetchJSON := boundedRuntime(t, readRuntimeFile(t, "00_prelude.js"), "function fetchJSON(", "\n  }\n")
	harness := `
var asked = 0, status = 404, timers = [], listeners = [];
var cfg = {load_url: 'api/sessions/{id}'}, activeSessionId = 's1', reportPollGen = 0, reportPollAbort = null;
var cortexObsSince = '', bgRunId = '', msgsF = 'messages', channelTranscript = false;
var window = {};
var document = {hidden: true,
  addEventListener: function(ev, fn) { if (ev === 'visibilitychange') listeners.push(fn); },
  removeEventListener: function(ev, fn) { listeners = listeners.filter(function(f) { return f !== fn; }); }};
function stopChannelPolling() {}
function substituteExtras(u) { return u; }
function showBackgroundRun() { return false; }
function setTimeout(fn, ms) { timers.push(ms); }
function fetch(url, opts) {
  asked++;
  return Promise.resolve({ok: status === 200, status: status,
    text: function() { return Promise.resolve('not found'); },
    headers: {get: function() { return 'application/json'; }},
    json: function() { return Promise.resolve({messages: []}); }});
}
` + fetchJSON + `
` + poll + `
function settle() { return new Promise(function(r) { global.setTimeout(r, 20); }); }
startReportPolling('s1');
settle().then(function() {
  if (asked !== 1) throw new Error('asked ' + asked);
  if (timers.length) throw new Error('a thread that is gone was asked for again: ' + timers.join(','));
  if (listeners.length !== 1) throw new Error('no second try waits for the page to be shown');
  listeners[0](); // shown while still hidden: nothing
  if (asked !== 1) throw new Error('asked again while hidden');
  document.hidden = false; status = 500;
  listeners[0]();
  return settle();
}).then(function() {
  if (asked !== 2) throw new Error('shown again, it did not ask once more: ' + asked);
  if (timers.join(',') !== '6000') throw new Error('a failure that is not "gone" lost the tick: ' + timers.join(','));
  console.log('OK');
}).catch(function(e) { console.log('FAIL ' + e.message); });
`
	tmp := filepath.Join(t.TempDir(), "cardpoll.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "OK" {
		t.Fatalf("card poll:\n%s", out)
	}
}

// A reply written after a card shows below it. A tool called before any text
// made the round's reply bubble early and hidden, the card the tool drew went
// after it, and the text that followed filled the early bubble, above the
// card: an agent's to-do list drew under the reply written after it. A hidden
// bubble now moves below what was drawn after it when its first text arrives;
// a bubble already showing never moves, and with nothing after it nothing
// changes.
func TestAReplyWrittenAfterACardShowsBelowIt(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	// Both ways a reply's first text reaches the screen settle it first.
	for _, fn := range []string{"showVisible", "finalizeMessage"} {
		if !strings.Contains(runtimeFunc(t, src, fn), "settleBelowCards(m);\n        unmarkEmptyBubble(m);") {
			t.Errorf("%s shows a reply's first text without settling it below the cards drawn after it", fn)
		}
	}
	fns := runtimeFunc(t, src, "settleBelowCards") + "\n" + runtimeFunc(t, src, "keepPendingInterjectionsLast")
	harness := `
function classList(list) {
  var set = list.slice();
  return {
    add: function(c) { if (set.indexOf(c) < 0) set.push(c); },
    remove: function(c) { var at = set.indexOf(c); if (at >= 0) set.splice(at, 1); },
    contains: function(c) { return set.indexOf(c) >= 0; },
  };
}
// A log just real enough: ordered children, append-moves, siblings.
var convoLog = {
  kids: [],
  appendChild: function(n) { var at = this.kids.indexOf(n); if (at >= 0) this.kids.splice(at, 1); this.kids.push(n); n.parentNode = this; },
  querySelectorAll: function() { return []; },
};
function node(name, classes) {
  var n = {name: name, classList: classList(classes || [])};
  Object.defineProperty(n, 'nextElementSibling', {get: function() {
    var at = convoLog.kids.indexOf(n);
    return at >= 0 && at + 1 < convoLog.kids.length ? convoLog.kids[at + 1] : null;
  }});
  return n;
}
function order() { return convoLog.kids.map(function(n) { return n.name; }).join(' '); }
` + fns + `

// The live case: the question, the round's early hidden bubble, the to-do
// card the tool drew, the waiting dots. Text arrives in the early bubble.
var question = node('question'), reply = node('reply', ['ui-agent-msg-empty']), todo = node('todo');
var thinkingEl = node('dots');
[question, reply, todo, thinkingEl].forEach(function(n) { convoLog.appendChild(n); });
settleBelowCards({bubble: reply});
if (order() !== 'question todo reply dots') throw new Error('the reply stayed above the card it followed: ' + order());

// A bubble already showing is where the reader saw it: it never moves.
convoLog.kids = [];
var shown = node('shown'), card = node('card');
[shown, card, thinkingEl].forEach(function(n) { convoLog.appendChild(n); });
settleBelowCards({bubble: shown});
if (order() !== 'shown card dots') throw new Error('a bubble on screen moved: ' + order());

// Nothing drawn after it but the dots and other hidden bubbles: it stays.
convoLog.kids = [];
var alone = node('alone', ['ui-agent-msg-empty']), other = node('other', ['ui-agent-msg-empty']);
[alone, other, thinkingEl].forEach(function(n) { convoLog.appendChild(n); });
settleBelowCards({bubble: alone});
if (order() !== 'alone other dots') throw new Error('a bubble with nothing drawn after it moved: ' + order());

console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "settle.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("a reply can still show above the card it followed:\n%s", out)
	}
}

// A message's body fits what was said (align-self rather than stretch), so it
// is as wide as its widest unbreakable line unless something holds it: a code
// block with a long signed URL in it made the reply as wide as the line, ran
// it off the conversation's right edge, and on a phone pushed the page out
// from under the session list. Held to the message's width, the block
// scrolls in its own box, as a wide table does.
func TestAMessageBodyIsNoWiderThanItsMessage(t *testing.T) {
	m := regexp.MustCompile(`(?m)^\.ui-agent-msg-body\s*\{([^}]*)\}`).FindStringSubmatch(runtimeCSS)
	if m == nil {
		t.Fatal("the .ui-agent-msg-body rule is gone")
	}
	body := strings.ReplaceAll(m[1], " ", "")
	if strings.Contains(body, "align-self:flex-") && !strings.Contains(body, "max-width:100%") {
		t.Errorf("a message body sized to what it holds has no max-width, so a long code line widens the reply past the conversation:\n%s", m[1])
	}
}

// A toolbar menu sits where its first action is declared, among the flat
// buttons: a page that declares a menu first gets it first, and one that
// declares its menus last keeps them last.
func TestAToolbarMenuSitsWhereItsFirstActionIsDeclared(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	i := strings.Index(src, "    (function() {\n      // A menu sits where its first action is declared")
	if i < 0 {
		t.Fatal("the toolbar's action loop is gone from the runtime")
	}
	end := strings.Index(src[i:], "\n    })();")
	if end < 0 {
		t.Fatal("could not bound the toolbar's action loop")
	}
	loop := src[i : i+end+len("\n    })();")]
	bar := func(actions string) string {
		return runNode(t, `
var drawn = [];
var actionsBar = {appendChild: function(x) { drawn.push(x.label || x.children[0]); }};
function el(tag, attrs, children) { return {children: children || [], appendChild: function() {}, addEventListener: function() {}}; }
function makeActionButton(a) { return {label: a.label}; }
function runToolbarAction() {}
function setOpenTopbarMenu() {}
function clearOpenTopbarMenu() {}
var window = {uiDropdown: function() { return {close: function() {}}; }};
var cfg = {actions: `+actions+`};
`+loop+`
console.log(drawn.join(' | '));`)
	}
	for _, c := range []struct{ actions, want string }{
		{`[{label:'Settings',group:'Project'},{label:'Changes'},{label:'Copy',group:'Project'},{label:'Patch',group:'Download'},{label:'Run'}]`,
			"Project ▾ | Changes | Download ▾ | Run"},
		{`[{label:'New'},{label:'Edit'},{label:'Map',group:'More'},{label:'Clear',group:'More'}]`,
			"New | Edit | More ▾"},
	} {
		if got := bar(c.actions); got != c.want {
			t.Errorf("the bar reads %q, want %q", got, c.want)
		}
	}
}
