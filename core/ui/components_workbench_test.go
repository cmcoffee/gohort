package ui

// A menu item that follows the open record (WorkbenchAction.OnlyIf and
// CountField), and window.uiWorkbenchOpen opening a record the way a click on
// it in the list would.

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestAMenuItemFollowsTheOpenRecord(t *testing.T) {
	raw, _ := json.Marshal(WorkbenchAction{Label: "Waiting", Kind: "client", OnlyIf: "waiting", CountField: "waiting"})
	if !strings.Contains(string(raw), `"only_if":"waiting","count_field":"waiting"`) {
		t.Errorf("the wire form: %s", raw)
	}
	if plain, _ := json.Marshal(WorkbenchAction{Label: "x"}); strings.Contains(string(plain), "only_if") || strings.Contains(string(plain), "count_field") {
		t.Errorf("unset, they ride on every action: %s", plain)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "70_misc.js")
	harness := wbHarnessPrelude + src + `

components.workbench_panel({
  list_url: 'docs', record_url: 'doc?id={id}', body_field: 'html', body_is_html: true,
  viewer_actions: [{label: 'Revise', kind: 'menu', children: [
    {label: 'Check', kind: 'client', url: 'x'},
    {label: 'Waiting', kind: 'client', url: 'y', only_if: 'waiting', count_field: 'waiting'},
  ]}, {label: 'Library', kind: 'menu', scope: 'library', children: [
    {label: 'Import', kind: 'client', url: 'imp', confirm: 'Import?'},
  ]}],
});
// A library menu's items take its scope, so they run with nothing open (here
// as far as their confirm; an item without the scope stops before it).
var asked = [];
window.uiConfirm = function(q) { asked.push(q); return new Promise(function() {}); };
var lib = menus.filter(function(x) { return x.trigger.textContent === 'Library ▾'; })[0];
if (!lib) throw new Error('no Library menu');
lib.opts.items()[0].onClick();
if (asked.join() !== 'Import?') throw new Error('a library item did not run with nothing open: ' + asked.join());
var m = menus.filter(function(x) { return x.trigger.textContent === 'Revise ▾'; })[0];
if (!m) throw new Error('no Revise menu');
// What the menu lists when it opens: its items are made then, from the
// record open at that moment.
function shown() { return m.opts.items().map(function(it) { return it.label; }).join(','); }

if (typeof window.uiWorkbenchOpen !== 'function') throw new Error('no window.uiWorkbenchOpen');
Promise.resolve()
  .then(function() { window.uiWorkbenchOpen('busy'); return tick(); })
  .then(function() {
    if (fetched.indexOf('doc?id=busy') < 0) throw new Error('uiWorkbenchOpen fetched ' + fetched.join(','));
    if (shown() !== 'Check,Waiting (3)') throw new Error('with some waiting the menu lists ' + shown());
    window.uiWorkbenchOpen('idle');
    return tick();
  })
  .then(function() {
    if (shown() !== 'Check') throw new Error('with none waiting the menu lists ' + shown());
    console.log('OK');
  })
  .catch(function(e) { console.log('FAIL ' + e.message); });
`
	tmp := filepath.Join(t.TempDir(), "wb.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("a menu item does not follow the open record:\n%s", out)
	}
}

// wbHarnessPrelude is a DOM just big enough for the workbench panel: nodes
// that hold children (contains walks them), window listeners kept so a test
// can fire them, menus recorded as they are anchored, and records served by id.
const wbHarnessPrelude = `
function node(tag) {
  return {
    tagName: tag, value: '', textContent: '', className: '', disabled: false, hidden: false,
    style: {}, children: [], files: [],
    appendChild: function(c) { this.children.push(c); c.parent = this; return c; },
    insertBefore: function(c) { this.children.unshift(c); c.parent = this; return c; },
    removeChild: function() {}, remove: function() {},
    setAttribute: function(k, v) { this['attr_' + k] = v; },
    getAttribute: function(k) { return this['attr_' + k] === undefined ? null : this['attr_' + k]; },
    removeAttribute: function(k) { delete this['attr_' + k]; },
    addEventListener: function(k, fn) { (this.on = this.on || {})[k] = fn; },
    querySelector: function() { return null; }, querySelectorAll: function() { return []; },
    focus: function() {},
    contains: function(n) { for (; n; n = n.parent) if (n === this) return true; return false; },
    classList: {add: function(){}, remove: function(){}, toggle: function(){}},
    set innerHTML(v) { this._html = v; this.children = []; },
    get innerHTML() { return this._html || ''; },
  };
}
global.document = {
  createElement: node, createTextNode: function(t) { return {text: t}; },
  addEventListener: function() {}, removeEventListener: function() {}, body: node('body'),
  querySelector: function() { return null; }, querySelectorAll: function() { return []; },
};
var menus = [], listeners = {};
global.window = {
  addEventListener: function(k, fn) { (listeners[k] = listeners[k] || []).push(fn); },
  uiDropdown: function(trigger, opts) {
    var open = false;
    menus.push({trigger: trigger, opts: opts});
    return {open: function() { open = true; }, close: function() { open = false; },
            toggle: function() { open = !open; }, isOpen: function() { return open; }};
  }};
function fire(name, detail) { (listeners[name] || []).forEach(function(fn) { fn({detail: detail}); }); }
function el(tag, attrs, kids) {
  var n = node(tag);
  Object.keys(attrs || {}).forEach(function(k) {
    if (k === 'class') n.className = attrs[k];
    else if (k === 'text') n.textContent = attrs[k];
    else if (typeof attrs[k] === 'function') n[k] = attrs[k];
    else n.setAttribute(k, attrs[k]), n[k] = attrs[k];
  });
  (kids || []).forEach(function(k) { n.appendChild(k); });
  return n;
}
var components = {};
function mountComponent() {}
function makePaneSwitch() { return {el: node('div'), show: function() {}}; }
function makeDrawer() { return {mobileHdr: node('div'), backdrop: node('div'), mobileTitle: node('div'), closeDrawer: function(){}}; }
function uiRenderMarkdown(host, md) { host._md = md; }
function showToast() {}
var records = {busy: {id: 'busy', html: 'b', waiting: 3}, idle: {id: 'idle', html: 'i', waiting: 0}};
var fetched = [];
function fetchJSON(url) {
  fetched.push(url);
  if (url.indexOf('docs') === 0) return Promise.resolve([{id: 'busy', title: 'Busy'}, {id: 'idle', title: 'Idle'}]);
  return Promise.resolve(records[(url.match(/id=([^&]+)/) || [])[1]]);
}
global.fetch = function() { return Promise.resolve({ok: true, text: function() { return Promise.resolve(''); }}); };
function tick(ms) { return new Promise(function(r) { setTimeout(r, ms || 1); }); }

`

// The record the chat is working on shows that it is: a live line over it
// with the steps, the one under way and the seconds, a Stop that stops the
// chat's run, and the run's own ending, kept a moment. Only its own chat's
// turns count, and it goes when another record is opened.
func TestTheOpenRecordShowsTheChatWorkingOnIt(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	// The chat says when a turn starts, takes a step and ends, naming itself.
	chat := readRuntimeFile(t, "30_agent_loop_panel.js")
	section := func(from, to string) string {
		i := strings.Index(chat, from)
		if i < 0 {
			t.Fatalf("%q not in the chat panel", from)
		}
		rest := chat[i:]
		if j := strings.Index(rest, to); j > 0 {
			return rest[:j]
		}
		return rest
	}
	for _, c := range []struct{ where, to, event string }{
		{"function disableInput() {", "\n    }\n", "ui-agent-turn-started"},
		{"function enableInput() {", "\n    }\n", "ui-agent-turn-done"},
		{"case 'tool_call': {", "break;\n        }", "ui-agent-turn-step"},
		{"case 'block':", "break;", "ui-agent-turn-progress"},
	} {
		if body := section(c.where, c.to); !strings.Contains(body, "new CustomEvent('"+c.event+"', {detail: {panel: ") {
			t.Errorf("%s does not announce %s with its panel", c.where, c.event)
		}
	}
	// A block announces its progress only when it carries some.
	if !strings.Contains(section("case 'block':", "break;"), "if (ev.progress && ev.progress.total) {\n            try { window.dispatchEvent(new CustomEvent('ui-agent-turn-progress'") {
		t.Error("a block's progress is not announced when it has some")
	}

	harness := wbHarnessPrelude + readRuntimeFile(t, "70_misc.js") + `
var panel = components.workbench_panel({list_url: 'docs', record_url: 'doc?id={id}', body_field: 'html', body_is_html: true,
  chat: {send_url: 'chat/send'}});
function child(n, cls) { return n.children.filter(function(c) { return c.className === cls; })[0]; }
var center = child(panel, 'ui-wb-col ui-wb-viewer'), right = child(panel, 'ui-wb-col ui-wb-chat');
var line = child(center, 'ui-wb-working'), text = line.children[0], stop = line.children[1];
var chat = node('div'); right.appendChild(chat);
var cancelled = 0;
right.querySelector = function(sel) { return sel === '.ui-agent-cancel' ? {click: function() { cancelled++; }} : null; };
var other = node('div');
function must(ok, what) { if (!ok) throw new Error(what + ' | line: ' + text.textContent + ' display=' + line.style.display); }

Promise.resolve()
  .then(function() { window.uiWorkbenchOpen('busy'); return tick(); })
  .then(function() {
    must(line.style.display === 'none', 'shown with nothing running');
    fire('ui-agent-turn-started', {panel: other});
    must(line.style.display === 'none', 'another chat turned it on');
    fire('ui-agent-turn-started', {panel: chat});
    must(line.style.display === '' && /^[⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏] Assistant is working on this$/.test(text.textContent), 'not started');
    fire('ui-agent-turn-step', {panel: other, name: 'x'});
    fire('ui-agent-turn-step', {panel: chat, name: 'edit_section'});
    must(/ - 1 step, now edit section$/.test(text.textContent), 'a step');
    fire('ui-agent-turn-progress', {panel: other, done: 9, total: 9, label: 'x'});
    must(/ - 1 step, now edit section$/.test(text.textContent), 'another chat set the list');
    fire('ui-agent-turn-progress', {panel: chat, done: 2, total: 5, label: 'Write the intro'});
    must(/ - 2 of 5, now Write the intro$/.test(text.textContent), 'a checklist');
    fire('ui-agent-turn-progress', {panel: chat, done: 5, total: 5, label: 'Write the intro'});
    must(/ - 5 of 5$/.test(text.textContent), 'a finished checklist still names a step');
    fire('ui-agent-turn-progress', {panel: chat, done: 2, total: 5, label: 'Write the intro'});
    fetched = [];
    return tick(1700);
  })
  .then(function() {
    must(fetched.indexOf('doc?id=busy') >= 0, 'the record is not re-read as the run goes: ' + fetched.join(','));
    stop.on.click();
    must(cancelled === 1 && / is stopping/.test(text.textContent), 'Stop');
    fire('ui-agent-turn-done', {panel: chat});
    must(/^Assistant stopped - 2 of 5 done - \d+s$/.test(text.textContent) && line.getAttribute('data-done') === '1' &&
      stop.style.display === 'none' && line.style.display === '', 'the ending');
    fire('ui-agent-turn-started', {panel: chat});
    must(line.getAttribute('data-done') === null && / is working on this$/.test(text.textContent), 'a second run');
    window.uiWorkbenchOpen('idle');
    return tick();
  })
  .then(function() {
    must(line.style.display === 'none', 'still shown over another record');
    fire('ui-agent-turn-step', {panel: chat, name: 'x'});
    must(line.style.display === 'none', 'a step brought it back over another record');
    console.log('OK');
    process.exit(0);
  })
  .catch(function(e) { console.log('FAIL ' + e.message); process.exit(1); });
`
	tmp := filepath.Join(t.TempDir(), "wb.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the open record does not show the chat working on it:\n%s", out)
	}
}

// A list with ParentField nests rows under the row they name, folds them
// behind an arrow, opens the way to the open record, keeps a row whose
// parents loop rather than losing it, and asks, on deleting a row with rows
// under it, whether they go with it.
func TestANestedListFoldsAndAsksAboutWhatIsUnder(t *testing.T) {
	raw, _ := json.Marshal(WorkbenchPanel{ParentField: "parent", ChildNoun: "pages"})
	if !strings.Contains(string(raw), `"parent_field":"parent","child_noun":"pages"`) {
		t.Errorf("the wire form: %s", raw)
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	harness := wbHarnessPrelude + readRuntimeFile(t, "70_misc.js") + `
var items = [{id:'a',title:'A'},{id:'b',title:'B',parent:'a'},{id:'c',title:'C',parent:'b'},{id:'d',title:'D'},
  {id:'o',title:'O',parent:'gone'},{id:'x',title:'X',parent:'y'},{id:'y',title:'Y',parent:'x'}];
fetchJSON = function(url) {
  if (url.indexOf('docs') === 0) return Promise.resolve(items);
  return Promise.resolve({id: (url.match(/id=([^&]+)/) || [])[1], html: 'x'});
};
var deleted = [], chosen = null, asked = null, confirmed = 0;
global.fetch = function(url, opts) {
  if (opts && opts.method === 'DELETE') deleted.push(url);
  return Promise.resolve({ok: true, text: function() { return Promise.resolve(''); }});
};
window.uiChoose = function(msg, opts) { asked = {msg: msg, opts: opts}; return Promise.resolve(chosen); };
window.uiConfirm = function() { confirmed++; return Promise.resolve(true); };
var panel = components.workbench_panel({list_url: 'docs', record_url: 'doc?id={id}', body_field: 'html', body_is_html: true,
  delete_url: 'doc?id={id}', parent_field: 'parent', child_noun: 'pages'});
function rows(n, out) {
  out = out || [];
  (n.children || []).forEach(function(c) { if (c.className === 'ui-wb-item') out.push(c); rows(c, out); });
  return out;
}
function shown() { return rows(panel).map(function(r) { return r.children[1].textContent + r.getAttribute('data-depth'); }).join(' '); }
function row(label) { return rows(panel).filter(function(r) { return r.children[1].textContent === label; })[0]; }
function must(ok, what) { if (!ok) throw new Error(what + ' | shown: ' + shown()); }
function tick() { return new Promise(function(r) { setTimeout(r, 5); }); }
var ev = {stopPropagation: function() {}};

tick()
  .then(function() {
    must(shown() === 'A0 D0 O0 X0 Y0', 'folded: the tops, a missing parent at the top, a loop not lost');
    must(row('A').children[0].textContent === '▸' && row('D').children[0].disabled, 'the arrows');
    row('A').children[0].on.click(ev);
    return tick();
  })
  .then(function() {
    must(shown() === 'A0 B1 D0 O0 X0 Y0' && row('A').children[0].textContent === '▾', 'A opened');
    must(row('B').style.paddingLeft === '1.7rem', 'indent ' + row('B').style.paddingLeft);
    row('A').children[0].on.click(ev);
    return tick();
  })
  .then(function() {
    must(shown() === 'A0 D0 O0 X0 Y0', 'A folded again');
    window.uiWorkbenchOpen('c');
    fire('ui-data-changed', {sources: ['docs']});
    return tick();
  })
  .then(function() {
    must(shown() === 'A0 B1 C2 D0 O0 X0 Y0', 'the way to the open record opens');
    chosen = null;
    row('A').children[2].on.click(ev);
    return tick();
  })
  .then(function() {
    must(asked && /It has 2 pages under it/.test(asked.msg) && asked.opts[0].value === 'delete' && asked.opts[1].value === 'lift', 'the question: ' + JSON.stringify(asked));
    must(deleted.length === 0, 'dismissed, it deleted');
    chosen = 'lift';
    row('A').children[2].on.click(ev);
    return tick();
  })
  .then(function() {
    must(deleted[0] === 'doc?id=a&children=lift', 'lift went as ' + deleted[0]);
    asked = null;
    row('D').children[2].on.click(ev);
    return tick();
  })
  .then(function() {
    must(!asked && confirmed === 1 && deleted[1] === 'doc?id=d', 'a row with nothing under it: ' + deleted[1]);
    console.log('OK');
    process.exit(0);
  })
  .catch(function(e) { console.log('FAIL ' + e.message); process.exit(1); });
`
	tmp := filepath.Join(t.TempDir(), "wb.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the nested list does not hold its contract:\n%s", out)
	}
}

// FullView goes out on the wire only when asked for, and the runtime it
// switches on hides the chat, not the list, on wide screens only: a choice
// remembered from a desktop must not hide a phone's chat.
func TestWorkbenchFullViewIsOptInAndWideOnly(t *testing.T) {
	on, _ := json.Marshal(WorkbenchPanel{ListURL: "docs", FullView: true})
	if !strings.Contains(string(on), `"full_view":true`) {
		t.Errorf("full_view missing from the wire form: %s", on)
	}
	off, _ := json.Marshal(WorkbenchPanel{ListURL: "docs"})
	if strings.Contains(string(off), "full_view") {
		t.Errorf("full_view sent when not asked for: %s", off)
	}
	css, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(css), "@media (min-width: 701px) {\n  .ui-wb.ui-wb-full > .ui-wb-chat { display: none; }\n}") {
		t.Error("the chat's hiding is not limited to wide screens")
	}
	if strings.Contains(string(css), ".ui-wb-full > .ui-wb-list") {
		t.Error("the full view hides the list")
	}
}

// The viewer uses the middle of a wide screen without being asked: the text
// at a 64rem measure, and code, tables and pictures standing on their own
// line spreading past it, as far as their content needs and never past the
// viewer. Prose is not let loose to the viewer's width, and a report dialog's
// markdown is left alone.
func TestWorkbenchViewerUsesTheMiddle(t *testing.T) {
	css, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"--wb-measure: 64rem;",
		".ui-wb-viewer-body { container-type: inline-size; --wb-wide: calc(var(--wb-measure) * 1.5); }",
		".ui-wb-viewer-body .ui-wb-md pre, .ui-wb-viewer-body .ui-wb-md table, .ui-wb-viewer-body .ui-wb-md img.ui-wb-fig {",
		"max-width: min(var(--wb-wide), 100cqi);",
		".ui-wb-viewer-body .ui-wb-md pre, .ui-wb-viewer-body .ui-wb-md table { width: max-content; min-width: 100%; }",
		// The chat's share is of the workbench, which stops at --wb-max; of
		// the window it squeezed the document on a very wide screen. And it
		// stops at 480px: wider, it took the room the document wanted.
		".ui-wb-chat   { flex: 0 0 clamp(360px, 26%, 480px); }",
		"--wb-max: 2560px;",
	} {
		if !strings.Contains(string(css), want) {
			t.Errorf("viewer: missing %q", want)
		}
	}
	i := strings.Index(string(css), ".ui-wb-viewer-body { container-type: inline-size;")
	if i < 0 || !strings.Contains(string(css)[strings.LastIndex(string(css)[:i], "@media"):i], "@media (min-width: 701px)") {
		t.Error("the spread is not limited to wide screens")
	}
	if strings.Contains(string(css), ".ui-wb-md img {") || strings.Contains(string(css), ".ui-wb-md img,") {
		t.Error("every picture spreads, including one inside a sentence")
	}
	if strings.Contains(string(css), ".ui-wb-md p {") || strings.Contains(string(css), ".ui-wb-md p,") {
		t.Error("the prose is widened past the measure")
	}
}
