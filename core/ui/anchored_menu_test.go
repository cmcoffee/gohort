package ui

// A sidebar dropdown has to escape the pane it opens from.
//
// Nested in the rail it is at the mercy of every ancestor: the rail is
// overflow:hidden, on a phone it is a transformed full-screen drawer, and a
// list_position:"modal" panel puts the whole rail inside a scrolling dialog
// body. The symptom is a toggle that appears to do nothing — the menu opened,
// it just had nowhere to be, which is why it behaved differently on a phone
// than on a desktop with a tall rail and room to spare.

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestAnchoredMenuPlacesItselfOnScreen(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	i := strings.Index(src, "window.uiAnchorMenu = function(")
	if i < 0 {
		t.Fatal("uiAnchorMenu is gone")
	}
	end := strings.Index(src[i:], "\n  };")
	if end < 0 {
		t.Fatal("could not bound uiAnchorMenu")
	}
	fn := src[i : i+end+len("\n  };")]

	harness := `
var appendedTo = null;
global.window = {innerWidth: 400, addEventListener: function() {}};
global.document = {body: {appendChild: function(n) { appendedTo = n; }}};
function stubMenu(width) {
  return {style: {}, offsetWidth: width};
}
function stubToggle(rect) { return {getBoundingClientRect: function() { return rect; }}; }
` + fn + `

// Left-aligned under its toggle, and out of every clipping ancestor.
var menu = stubMenu(150);
var a = window.uiAnchorMenu(stubToggle({left: 20, right: 46, bottom: 60}), menu);
if (appendedTo !== menu) throw new Error('the menu was not lifted out to the body');
if (menu.style.position !== 'fixed') throw new Error('nested positioning survives: ' + menu.style.position);
if (a.isOpen()) throw new Error('a menu starts closed');
a.open();
if (!a.isOpen()) throw new Error('open did not show it');
if (menu.style.top !== '64px') throw new Error('wrong top: ' + menu.style.top);
if (menu.style.left !== '20px') throw new Error('wrong left: ' + menu.style.left);

// Above the modal stack (1000 + depth*10) — a menu opened from inside a dialog
// has to be over it — and below toasts at 9000.
var z = parseInt(menu.style.zIndex, 10);
if (!(z > 1000 && z < 9000)) throw new Error('z-index does not clear modals and stay under toasts: ' + z);

// Right-aligned hangs off the toggle's right edge.
var m2 = stubMenu(150);
var b = window.uiAnchorMenu(stubToggle({left: 300, right: 340, bottom: 50}), m2, {align: 'right'});
b.open();
if (m2.style.left !== '190px') throw new Error('right-align wrong: ' + m2.style.left);

// A narrow screen pulls it back on rather than letting it run off the edge.
var m3 = stubMenu(150);
var c = window.uiAnchorMenu(stubToggle({left: 380, right: 396, bottom: 30}), m3);
c.open();
if (m3.style.left !== '246px') throw new Error('did not pull back on screen: ' + m3.style.left);

// And never off the left either, on a screen narrower than the menu.
global.window.innerWidth = 100;
var m4 = stubMenu(150);
var d = window.uiAnchorMenu(stubToggle({left: 10, right: 30, bottom: 20}), m4);
d.open();
if (m4.style.left !== '4px') throw new Error('went off the left edge: ' + m4.style.left);

d.close();
if (d.isOpen()) throw new Error('close did not hide it');

console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "anchor.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("uiAnchorMenu does not place correctly:\n%s", out)
	}
}

// A topbar that holds controls must be visible, and whether it holds any is a
// question about its contents, not about what the app declared.
//
// Several things land in that bar which cfg.actions knows nothing about — the
// Sessions button a list_position:"modal" panel needs, the nav dropdowns. The
// rule used to be "hide it when cfg.actions is empty", and what kept such a bar
// on screen was an unconditional force-show from a control that happened to
// always exist. When that control became conditional, a panel whose only topbar
// control was Sessions lost its way back to past conversations.
func TestTheActionBarShowsWhenItHasContents(t *testing.T) {
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	if !strings.Contains(src, "actionsBar.style.display = actionsBar.childNodes.length ? '' : 'none'") {
		t.Error("the action bar's visibility is not decided by what is in it")
	}
	if strings.Contains(src, "if ((cfg.actions || []).length === 0) actionsBar.style.display = 'none'") {
		t.Error("the declaration count is back; it hides a bar that still holds the Sessions button")
	}
}

// {scope} lets a panel mounted inside a host component ask its endpoints about
// the host's OPEN record, read at request time.
//
// The alternative the workbench shipped with was a server-side "current",
// POSTed fire-and-forget when a record was selected. That is one slot per user:
// a second tab overwrites it, and a list fetched just after a switch can land
// before the write does and answer about the record you just left — a list that
// is sometimes right, sometimes stale, and sometimes empty.
func TestScopeTokenIsReadFromTheHostAtRequestTime(t *testing.T) {
	panel := readRuntimeFile(t, "30_agent_loop_panel.js")
	if !strings.Contains(panel, "function panelScope()") {
		t.Fatal("the {scope} reader is gone")
	}
	if !strings.Contains(panel, `wrap.closest('[data-ui-scope]')`) {
		t.Error("the scope must come from the enclosing host, not from panel-local state")
	}
	// Substituted inside substituteExtras, so every URL that already goes
	// through it (list, load, delete, status, send) gets the token for free.
	i := strings.Index(panel, "function substituteExtras(url)")
	if i < 0 {
		t.Fatal("substituteExtras is gone")
	}
	if !strings.Contains(panel[i:i+900], "{scope}") {
		t.Error("{scope} is not substituted where every other URL token is")
	}

	// And the host has to set it on every selection, including clearing it
	// when nothing is selected — a stale attribute is the same bug in a new place.
	wb := readRuntimeFile(t, "70_misc.js")
	if strings.Count(wb, "data-ui-scope") < 2 {
		t.Error("the workbench must set the scope when a record opens AND clear it when the selection goes away")
	}
}

// A server-posted card's provenance reaches its entry, and the export names
// the card by the kind and label the server stamped. Every such card used to
// export as "Scheduled: automated fire": the export read report_from off the
// entry, and nothing ever wrote it there.
func TestReportCardsExportByKind(t *testing.T) {
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	if !strings.Contains(src, "m.report_kind = meta.report_kind || '';") {
		t.Error("setMessageMeta must keep the card's kind on the entry")
	}
	// Three paths: session replay, context replay, and renderObservation,
	// which the live channel poll also draws through. They share
	// savedMessageMeta, which lists the fields once.
	if !strings.Contains(src, "report_from: m.report_from, report_kind: m.report_kind, report_detail: m.report_detail") ||
		strings.Count(src, "var meta = savedMessageMeta(m);\n") < 3 {
		t.Error("every render path must pass the report fields through to the entry")
	}
	// The kinds are the app's vocabulary: shown as sent, never a table here.
	if !strings.Contains(src, "return kind.charAt(0).toUpperCase() + kind.slice(1) + ': ' + (label || 'unlabelled');") {
		t.Error("the export must name the card by the kind the server stamped")
	}
	if !strings.Contains(src, "if (!kind) return 'Scheduled: ' + (label || 'automated fire');") {
		t.Error("a card with no kind is the original case and keeps its line")
	}
	// A card that records what came in and what was done splits at the
	// action lines: what came in is the request, the actions are the round.
	if !strings.Contains(src, "var cut = cardText.indexOf('\\n↳ ');") || !strings.Contains(src, "if (splitCard && next === splitCard.bubble) txt = splitCard.tail;") {
		t.Error("a card with action lines must split into what came in and what was done")
	}
}

// A maintenance pass can take minutes, so the row spins while it runs and
// shows what the pass reports. A static "..." is indistinguishable from a hung
// button, which is what it replaced.
func TestActionListSpinsAndShowsProgress(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	if strings.Contains(src, "status.textContent = '...';") {
		t.Error("the ellipsis is back; a long run must look alive")
	}
	for _, want := range []string{
		"var frames = '⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏'",
		"var spin = setInterval(paint, 120);",
		"if (typeof p.progress === 'string' && p.progress) { note = p.progress; return; }",
	} {
		if !strings.Contains(src, want) {
			t.Errorf("missing %q", want)
		}
	}
	// Both timers stop on either outcome, or the row spins forever.
	if strings.Count(src, "run.stop();") < 2 {
		t.Error("the spinner and the poll must be cleared on success AND failure")
	}
}

// A maintenance run outlives the page that started it, so a page arriving
// mid-run REJOINS it: same spinner, same live count, and it notices the end
// even though it has no POST to wait on. The first version painted the
// spinner inline in the click handler, so a returning page showed an idle
// row while the pass was still going.
func TestActionListRejoinsARunInProgress(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	if !strings.Contains(src, "function showRunning(sinceMs, onDone, firstNote) {") {
		t.Fatal("the running display must be startable, not a consequence of clicking")
	}
	// Both entrances use it: the click, and the arrival probe.
	if strings.Count(src, "showRunning(") < 3 {
		t.Error("the click and the arrival probe must share one running display")
	}
	if !strings.Contains(src, "if (p.outcome && onDone) onDone(p.outcome);") {
		t.Error("a watching page must notice the run ending; nothing else tells it")
	}
	if !strings.Contains(src, "if (!p || running) return;") {
		t.Error("the arrival probe must not fight a run this page already started")
	}
}

// uiRunButton is the one long-job button, an ActionList row's and a
// FormPanel Action's alike, run in node against a stub page. A page arriving
// mid-run rejoins it (spinner, the live count, Stop) and sees it end; a click
// confirms, POSTs, and either reports the reply or, for {running: true},
// watches the run to its outcome; Stop asks the cancel URL.
func TestARunButtonRejoinsWatchesAndStops(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "window.uiRunButton = function(o) {")
	end := strings.Index(src, "\n  // end uiRunButton")
	if i < 0 || end < i {
		t.Fatal("uiRunButton is gone")
	}
	fn := src[i:end]

	harness := `
var timers = [], calls = [], toasts = [], invalidated = [], replies = {};
global.window = {
  uiConfirm: function() { return Promise.resolve(true); },
  uiInvalidate: function(l) { invalidated.push(l.join(',')); }
};
global.setInterval = function(f) { timers.push(f); return timers.length; };
global.clearInterval = function(id) { timers[id - 1] = null; };
global.setTimeout = function() {};
function tick() { timers.forEach(function(f) { if (f) f(); }); }
function live() { return timers.filter(Boolean).length; }
function el(tag, attrs, children) {
  var n = {tag: tag, style: {}, textContent: (children || []).join(''), disabled: false};
  Object.keys(attrs || {}).forEach(function(k) { if (k !== 'style') n[k] = attrs[k]; });
  return n;
}
function showToast(m) { toasts.push(m); }
function fetchJSON(url, opts) {
  calls.push((opts && opts.method || 'GET') + ' ' + url);
  var r = replies[url];
  if (typeof r === 'function') r = r();
  return r instanceof Error ? Promise.reject(r) : Promise.resolve(r);
}
function settle() { return new Promise(function(r) { setImmediate(r); }); }
function must(ok, msg) { if (!ok) throw new Error(msg); }
` + fn + `
(async function() {
  // A page arriving mid-run picks it up where it is.
  replies['p'] = {progress: '3 of 10'};
  var rb = window.uiRunButton({label: 'Re-check', postTo: 'go', progressURL: 'p', cancelTo: 'stop', invalidate: ['list']});
  await settle(); await settle();
  must(rb.btn.disabled, 'a rejoined run leaves the button live');
  must(/3 of 10$/.test(rb.status.textContent), 'rejoined without the count: ' + rb.status.textContent);
  must(rb.stop && rb.stop.style.display === '', 'no Stop beside a rejoined run');
  // Stop asks; the run's own ending clears the row.
  replies['stop'] = {message: 'stopping'};
  rb.stop.onclick();
  await settle();
  must(calls.indexOf('POST stop') >= 0, 'Stop did not ask the cancel URL');
  must(rb.stop.disabled, 'Stop can be pressed twice');
  replies['p'] = {outcome: 'stopped at 4 of 10'};
  tick(); await settle(); await settle();
  must(rb.status.textContent === 'stopped at 4 of 10', 'the ending was not shown: ' + rb.status.textContent);
  must(!rb.btn.disabled && rb.stop.style.display === 'none', 'the row did not settle');
  must(live() === 0, 'timers left running: ' + live());
  must(invalidated.join('|') === 'list', 'what it changed was not refreshed');

  // A click that comes back done says so and refreshes.
  calls = []; invalidated = [];
  replies['p'] = {};
  var done = null;
  var rb2 = window.uiRunButton({label: 'Run', postTo: 'go', method: 'POST', confirm: 'sure?', progressURL: 'p',
    invalidate: ['list'], afterDone: function(r) { done = r; }});
  await settle();
  must(rb2.stop === null, 'Stop with nowhere to send it');
  replies['go'] = {message: 'all set'};
  await rb2.btn.onclick(); await settle();
  must(calls.indexOf('POST go') >= 0, 'the click did not POST');
  must(rb2.status.textContent === 'done' && toasts.indexOf('all set') >= 0, 'the reply was not reported');
  must(done && done.message === 'all set' && invalidated.join('|') === 'list', 'afterDone or invalidate missed');
  must(live() === 0, 'the spinner outlived the reply');

  // {running: true} keeps watching until the progress source has an outcome.
  replies['go'] = {running: true};
  replies['p'] = {progress: '1 of 2'};
  await rb2.btn.onclick(); await settle();
  tick(); await settle(); tick();
  must(rb2.btn.disabled && /1 of 2$/.test(rb2.status.textContent), 'a started run was not watched: ' + rb2.status.textContent);
  replies['p'] = {outcome: 'finished'};
  tick(); await settle(); await settle();
  must(rb2.status.textContent === 'finished' && !rb2.btn.disabled && live() === 0, 'a watched run did not end');

  // A refused confirm sends nothing; a failure clears the spinner.
  calls = [];
  window.uiConfirm = function() { return Promise.resolve(false); };
  await rb2.btn.onclick();
  must(calls.length === 0, 'a refused confirm still posted');
  window.uiConfirm = function() { return Promise.resolve(true); };
  replies['go'] = new Error('boom');
  await rb2.btn.onclick(); await settle(); await settle();
  must(toasts.indexOf('Failed: boom') >= 0 && !rb2.btn.disabled && live() === 0, 'a failure left the row spinning');
  console.log('OK');
})().catch(function(e) { console.log('FAIL ' + e.message); });
`
	tmp := filepath.Join(t.TempDir(), "runbutton.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("uiRunButton:\n%s", out)
	}
	// Both surfaces use it, rather than each keeping its own copy.
	for _, use := range []string{"var rb = window.uiRunButton({label: itemBtnText", "var rb = window.uiRunButton({label: a.label"} {
		if !strings.Contains(src, use) {
			t.Errorf("not on the shared button: %s", use)
		}
	}
}

// Vertically the menu fits the room it has: below the toggle, scrolling inside
// itself when taller than that, and upward only when it does not fit below and
// there is more room above. Scrolling its own list does not close it; only the
// toggle moving does.
func TestAnchoredMenuFitsTheScreenVertically(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	i := strings.Index(src, "window.uiAnchorMenu = function(")
	if i < 0 {
		t.Fatal("uiAnchorMenu is gone")
	}
	end := strings.Index(src[i:], "\n  };")
	if end < 0 {
		t.Fatal("could not bound uiAnchorMenu")
	}
	fn := src[i : i+end+len("\n  };")]

	harness := `
var onScroll = null;
global.window = {innerWidth: 400, innerHeight: 600, addEventListener: function(ev, fn) {
  if (ev === 'scroll') onScroll = fn;
}};
global.document = {body: {appendChild: function() {}}};
var inside = {};
function stubMenu(w, h) {
  return {style: {}, offsetWidth: w, offsetHeight: h,
          contains: function(n) { return n === inside; }};
}
function stubToggle(rect) { return {getBoundingClientRect: function() { return rect; }}; }
` + fn + `

// A toggle near the bottom of a phone screen opens the menu upward.
var up = stubMenu(200, 300);
var a = window.uiAnchorMenu(stubToggle({left: 20, right: 80, top: 530, bottom: 560}), up);
a.open();
if (up.style.top !== '226px') throw new Error('did not open upward: ' + up.style.top);
if (up.style.maxHeight !== '522px') throw new Error('upward cap wrong: ' + up.style.maxHeight);

// A tall menu under a toggle at the top stays below and scrolls inside itself.
var tall = stubMenu(200, 900);
var b = window.uiAnchorMenu(stubToggle({left: 20, right: 80, top: 20, bottom: 50}), tall);
b.open();
if (tall.style.top !== '54px') throw new Error('should open downward: ' + tall.style.top);
if (tall.style.maxHeight !== '542px') throw new Error('not capped to the room below: ' + tall.style.maxHeight);
if (tall.style.overflowY !== 'auto') throw new Error('a capped menu must scroll');

// Scrolling inside the menu leaves it open; a page scroll closes it.
onScroll({target: inside});
if (!b.isOpen()) throw new Error('scrolling the menu list closed it');
onScroll({target: {}});
if (b.isOpen()) throw new Error('a page scroll should close it');

console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "anchor_v.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("uiAnchorMenu does not fit vertically:\n%s", out)
	}
}

// A pinned block keeps its height. The conversation log is a flex column, and
// a flex item that scrolls may shrink below its content: once the thread
// outgrew the pane, a pinned plan was squeezed to its border and read as an
// empty bubble.
func TestAPinnedBlockDoesNotShrinkInTheThread(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatalf("reading runtime.css: %v", err)
	}
	css := string(b)
	i := strings.Index(css, ".ui-agent-convo-log > .ui-agent-pinned {")
	if i < 0 {
		t.Fatal("the pinned block rule is gone from runtime.css")
	}
	rule := css[i : i+strings.Index(css[i:], "}")]
	if !strings.Contains(rule, "flex-shrink: 0") {
		t.Error("a pinned block may shrink, and collapses to an empty box once the thread overflows")
	}
}

// Nothing directly inside a scrolling column of items shrinks. Every rule that
// makes a flex column scroll is a column of items, and an item in it that
// clips its own content shrinks below it once the column outgrows the pane.
// This finds every such column in runtime.css, so a new one is held to the
// shared no-shrink rule rather than found the way the last three were.
func TestNoItemInAScrollingColumnShrinks(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatalf("reading runtime.css: %v", err)
	}
	css := string(b)
	const marker = "Nothing directly inside a scrolling column of items shrinks."
	i := strings.Index(css, marker)
	if i < 0 {
		t.Fatal("the shared no-shrink rule is gone from runtime.css")
	}
	open := strings.Index(css[i:], "*/") + i + 2
	end := strings.Index(css[open:], "}") + open
	guard := css[open:end]
	if !strings.Contains(guard, "flex-shrink: 0") {
		t.Fatal("the shared rule no longer stops items shrinking")
	}
	// A column whose child is MEANT to give way is not a column of items.
	notALog := map[string]bool{".ui-cw-modal-box": true}
	column := regexp.MustCompile(`flex-direction:\s*column`)
	scrolls := regexp.MustCompile(`overflow(-y)?:\s*(auto|scroll)`)
	for _, m := range regexp.MustCompile(`([^{}]+)\{([^{}]*)\}`).FindAllStringSubmatch(css, -1) {
		if !column.MatchString(m[2]) || !scrolls.MatchString(m[2]) {
			continue
		}
		sel := m[1]
		if j := strings.LastIndex(sel, "*/"); j >= 0 {
			sel = sel[j+2:]
		}
		for _, s := range strings.Split(sel, ",") {
			s = strings.TrimSpace(s)
			if s == "" || notALog[s] || strings.ContainsAny(s, " >:") {
				continue
			}
			if !strings.Contains(guard, s+" > *") {
				t.Errorf("%s is a scrolling column, and its items may shrink: add %q to the shared no-shrink rule", s, s+" > *")
			}
		}
	}
}

// uiDropdown owns everything about a menu but its place on the screen: it
// is built when it opens and gone when it closes, a click elsewhere, Escape
// and a choice close it, one is open at a time, and nothing it listened for
// is left behind. uiActionMenu is built on it.
func TestADropdownOpensAndClosesItself(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	var fns []string
	for _, name := range []string{"uiAnchorMenu", "uiDropdown", "uiActionMenu"} {
		i := strings.Index(src, "window."+name+" = function(")
		if i < 0 {
			t.Fatalf("%s is gone", name)
		}
		// The dropdown's page-wide state sits just above it.
		if name == "uiDropdown" {
			if i = strings.Index(src, "var uiDropdownOpen = null"); i < 0 {
				t.Fatal("the dropdown's open-one state moved")
			}
		}
		end := strings.Index(src[i:], "\n  };")
		if end < 0 {
			t.Fatalf("could not bound %s", name)
		}
		fns = append(fns, src[i:i+end+len("\n  };")])
	}
	harness := `
function Listeners() { this.l = []; }
Listeners.prototype.add = function(ev, fn, cap) { this.l.push({ev: ev, fn: fn, cap: !!cap}); };
Listeners.prototype.remove = function(ev, fn, cap) {
  this.l = this.l.filter(function(x) { return !(x.ev === ev && x.fn === fn && x.cap === !!cap); });
};
Listeners.prototype.fire = function(ev, e) { this.l.filter(function(x) { return x.ev === ev; }).forEach(function(x) { x.fn(e); }); };
Listeners.prototype.count = function() { return this.l.length; };
function node(tag) {
  var ls = new Listeners();
  var n = {tagName: String(tag).toUpperCase(), style: {}, children: [], attrs: {}, parentNode: null,
    className: '', id: '', title: '', disabled: false, offsetWidth: 150, offsetHeight: 60, offsetParent: {},
    appendChild: function(k) { if (k.parentNode) k.parentNode.removeChild(k); this.children.push(k); k.parentNode = this; return k; },
    removeChild: function(k) { var i = this.children.indexOf(k); if (i >= 0) this.children.splice(i, 1); k.parentNode = null; return k; },
    setAttribute: function(k, v) { this.attrs[k] = String(v); },
    removeAttribute: function(k) { delete this.attrs[k]; },
    getAttribute: function(k) { return this.attrs[k]; },
    addEventListener: function(ev, fn, cap) { ls.add(ev, fn, cap); },
    removeEventListener: function(ev, fn, cap) { ls.remove(ev, fn, cap); },
    fire: function(ev, e) { e = e || {}; e.target = e.target || n; ls.fire(ev, e); },
    contains: function(x) { for (; x; x = x.parentNode) if (x === this) return true; return false; },
    focus: function() { document.activeElement = n; },
    querySelectorAll: function() {
      var out = [];
      (function walk(p) { p.children.forEach(function(c) { if (c.tagName === 'BUTTON' || c.tagName === 'A') out.push(c); walk(c); }); })(n);
      return out;
    },
    getBoundingClientRect: function() { return {left: 20, right: 46, top: 30, bottom: 60}; }};
  Object.defineProperty(n, 'textContent', {set: function(v) { this.children = []; this.text = v; }, get: function() { return this.text || this.children.map(function(c) { return c.textContent || ''; }).join(''); }});
  return n;
}
var winL = new Listeners(), docL = new Listeners();
global.window = {innerWidth: 800, innerHeight: 600, location: {href: '/app/'},
  addEventListener: function(ev, fn, cap) { winL.add(ev, fn, cap); },
  removeEventListener: function(ev, fn, cap) { winL.remove(ev, fn, cap); }};
global.document = {body: node('body'), createElement: node, activeElement: null,
  addEventListener: function(ev, fn, cap) { docL.add(ev, fn, cap); },
  removeEventListener: function(ev, fn, cap) { docL.remove(ev, fn, cap); }};
global.setTimeout = function(fn) { fn(); };
function check(ok, msg) { if (!ok) throw new Error(msg); }
` + strings.Join(fns, "\n") + `
var body = document.body;
var toggle = node('button');
body.appendChild(toggle);
var ran = [];
var dd = window.uiDropdown(toggle, {items: function() { return [
  {heading: 'Do'},
  {label: 'Rename', detail: 'Give it a new name', onClick: function(c) { ran.push(['rename', dd.isOpen(), c.toggle === toggle]); }},
  {label: 'Locked', disabled: true, onClick: function() { ran.push(['locked']); }},
  {separator: true},
  {label: 'Delete', danger: true, onClick: function() { ran.push(['delete']); }},
]; }});
check(toggle.attrs['aria-haspopup'] === 'menu' && toggle.attrs['aria-expanded'] === 'false', 'the toggle does not say it opens a menu');
check(body.children.length === 1, 'a menu is on the page before it opens');
var listening = winL.count() + docL.count();

// A press on the toggle opens it, built fresh, said on the toggle.
toggle.fire('click');
var box = dd.box();
check(dd.isOpen() && box && box.parentNode === body && box.attrs.role === 'menu', 'the toggle did not open it');
check(toggle.attrs['aria-expanded'] === 'true' && toggle.attrs['aria-controls'] === box.id, 'the toggle does not say it is open');
check(box.style.position === 'fixed', 'uiAnchorMenu did not place it');
var kinds = box.children.map(function(c) { return c.className; }).join(',');
check(kinds === 'ui-dropdown-heading,ui-dropdown-item,ui-dropdown-item,ui-dropdown-sep,ui-dropdown-item danger', 'the items drew as ' + kinds);
check(box.children[1].textContent === 'RenameGive it a new name' && box.children[1].attrs.role === 'menuitem', 'an item lost its words or role');

// A click on the toggle or inside is not a click elsewhere.
docL.fire('click', {target: toggle});
docL.fire('click', {target: box.children[0]});
check(dd.isOpen(), 'a click on the toggle or inside closed it');

// A disabled item does nothing; a choice closes the menu first, then runs.
box.children[2].fire('click');
check(!ran.length && dd.isOpen(), 'a disabled item ran or closed the menu');
box.children[1].fire('click');
check(ran.length === 1 && ran[0][0] === 'rename' && ran[0][1] === false && ran[0][2], 'the choice ran wrong: ' + JSON.stringify(ran));
check(!dd.isOpen() && box.parentNode === null && toggle.attrs['aria-expanded'] === 'false' && !toggle.attrs['aria-controls'], 'a choice left the menu');
check(winL.count() + docL.count() === listening, 'listeners were left behind: ' + (winL.count() + docL.count() - listening));

// A click elsewhere closes it, and a second press on the toggle does.
toggle.fire('click'); docL.fire('click', {target: body});
check(!dd.isOpen() && body.children.length === 1, 'a click elsewhere left it open');
toggle.fire('click'); toggle.fire('click');
check(!dd.isOpen(), 'a second press did not close it');

// The arrow keys walk the items that can be chosen, wrapping round.
toggle.fire('click'); box = dd.box(); toggle.focus();
var stopped = 0;
function key(k) { winL.fire('keydown', {key: k, preventDefault: function() {}, stopPropagation: function() { stopped++; }}); }
key('ArrowDown'); check(document.activeElement === box.children[1], 'ArrowDown did not reach the first item');
key('ArrowDown'); check(document.activeElement === box.children[4], 'ArrowDown did not skip the disabled one');
key('ArrowDown'); check(document.activeElement === box.children[1], 'ArrowDown did not wrap');
key('End'); check(document.activeElement === box.children[4], 'End did not reach the last');
key('Home'); check(document.activeElement === box.children[1], 'Home did not reach the first');
// Escape closes it, goes no further (a dialog under it stays), and hands focus back.
key('Escape');
check(!dd.isOpen() && stopped === 1 && document.activeElement === toggle, 'Escape did not close it cleanly');

// One open at a time, unless the second opens from inside the first.
var t2 = node('button'); body.appendChild(t2);
var dd2 = window.uiDropdown(t2, {role: 'dialog', fill: function(b) { var inner = node('button'); inner.id = 'inner'; b.appendChild(inner); }});
check(t2.attrs['aria-haspopup'] === 'dialog', 'a panel says it is a menu');
toggle.fire('click'); t2.fire('click');
check(!dd.isOpen() && dd2.isOpen(), 'two were open at once');
var inner = dd2.box().children[0];
var dd3 = window.uiDropdown(inner, {items: [{label: 'x'}]});
inner.fire('click');
check(dd2.isOpen() && dd3.isOpen(), 'one opened from inside another closed its parent');
// A panel stays open while a button in it is used.
dd3.close(); inner.fire('click'); dd3.close();
docL.fire('click', {target: inner});
check(dd2.isOpen(), 'a click inside a panel closed it');
// The page resizing closes it.
winL.fire('resize', {});
check(!dd2.isOpen() && body.children.length === 2, 'a resize left it open');
check(winL.count() + docL.count() === listening, 'listeners left after all that: ' + (winL.count() + docL.count() - listening));

// A fill in a menu: a button pressed in it is a choice.
var t4 = node('button'); body.appendChild(t4);
var dd4 = window.uiDropdown(t4, {fill: function(b) { var x = node('button'); b.appendChild(x); }});
t4.fire('click'); dd4.box().fire('click', {target: dd4.box().children[0]});
check(!dd4.isOpen(), 'a button in a menu fill did not close it');
// Except one that opens a menu of its own: that menu opens from inside this
// one, which stays open beneath it.
var t5 = node('button'); body.appendChild(t5);
var dd5 = window.uiDropdown(t5, {fill: function(b) { var x = node('button'); x.setAttribute('aria-haspopup', 'menu'); b.appendChild(x); }});
t5.fire('click'); dd5.box().fire('click', {target: dd5.box().children[0]});
check(dd5.isOpen(), 'a button that opens its own menu closed the menu it sits in');
dd5.close();

// uiActionMenu: the gear's items run their action or go to their page.
var got = null;
window.UIClientActions = {open_rules: function(ctx) { got = ctx; }};
var gear = node('a'); body.appendChild(gear);
var items = [{label: 'Rules', action: 'open_rules', title: 'House style'}, {label: 'Agent settings', url: 'chat/settings'}];
window.uiActionMenu(gear, items);
var m = gear._uiActionMenu.box();
check(m && m.children.length === 2 && m.children[0].title === 'House style', 'the action menu drew wrong');
m.children[0].fire('click');
check(got && got.button === gear && got.item === items[0] && !gear._uiActionMenu.isOpen(), 'the action did not run with its button');
window.uiActionMenu(gear, items);
gear._uiActionMenu.box().children[1].fire('click');
check(window.location.href === 'chat/settings', 'the link did not go: ' + window.location.href);
window.uiActionMenu(gear, items); window.uiActionMenu(gear, items);
check(!gear._uiActionMenu.isOpen(), 'a second press on the gear did not close it');
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "dropdown.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("uiDropdown:\n%s", out)
	}
}

// A step's summary words ("Tried the page: it has problems") ran into the
// time after them: the tool name had a gap, the words had none.
func TestAStepsWordsKeepAGapBeforeItsTime(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), ".ui-agent-step-line { margin-right: 0.5rem; }") {
		t.Error("a step's words have no gap before its time")
	}
}

// The bell, the Live menu and a pipeline's suggestions are uiDropdowns: the
// dropdown places them over everything (they used to sit at z-index 50 and
// 60 inside the header and the form, clipped by what held them and under any
// open dialog), closes them, and takes them off the page. So nothing in the
// stylesheet places them, and none of them listens for a click elsewhere on
// its own.
func TestTheHeaderAndSuggestionMenusAreDropdowns(t *testing.T) {
	for _, m := range []struct{ file, class string }{
		{"71_notice_bell.js", "ui-bell-panel"},
		{"99_epilogue.js", "ui-live-menu"},
		{"40_pipeline_panel.js", "ui-pl-prefill-menu"},
		{"30_agent_loop_panel.js", "ui-side-menu"},
		{"00_prelude.js", "ui-side-menu"},
		{"10_basics.js", "ui-row-menu"},
		{"70_misc.js", "ui-wb-menu"},
		{"99_epilogue.js", "ui-page-tabs-menu"},
		{"20_chat_panel.js", "ui-chat-tools-menu"},
	} {
		src := readRuntimeFile(t, m.file)
		at := strings.Index(src, "className: '"+m.class+"'")
		if at < 0 {
			t.Errorf("%s: .%s is not the class of a uiDropdown", m.file, m.class)
			continue
		}
		if open := strings.LastIndex(src[:at], "window.uiDropdown("); open < 0 || at-open > 300 {
			t.Errorf("%s: .%s is not made by window.uiDropdown", m.file, m.class)
		}
		rule := cssRule(t, ".ui-dropdown."+m.class)
		for _, prop := range []string{"position:", "top:", "left:", "right:", "z-index:"} {
			if strings.Contains(rule, prop) {
				t.Errorf(".%s sets %s: placement belongs to the dropdown", m.class, prop)
			}
		}
	}
	if strings.Contains(readRuntimeFile(t, "71_notice_bell.js"), "document.addEventListener('click'") {
		t.Error("the bell still listens for a click elsewhere itself; the dropdown does that")
	}
	// The two overflow menus keep the items that moved in a holder of their
	// own between openings (the workbench's enable pass reaches the toolbar's
	// there); each opening puts the holder in the box.
	for file, want := range map[string]string{
		"70_misc.js":     "className: 'ui-wb-menu ui-wb-more-menu', fill: function(box) { box.appendChild(moreMenu); }});",
		"99_epilogue.js": "className: 'ui-page-tabs-menu', fill: function(box) { box.appendChild(menu); }})",
	} {
		if !strings.Contains(readRuntimeFile(t, file), want) {
			t.Errorf("%s: the overflow menu does not put its holder in the dropdown's box", file)
		}
	}
	// The top-bar menus: dropdowns whose rows live in a holder between
	// openings, and which keep the phone's sheet and its backdrop.
	agent := readRuntimeFile(t, "30_agent_loop_panel.js")
	for _, want := range []string{
		"window.uiDropdown(btn, {align: 'right', label: name, className: 'ui-channel-menu ui-topbar-sheet',\n          fill: function(box) { box.appendChild(panel); },\n          onOpen: function() { setOpenTopbarMenu(m.close);",
		"className: 'ui-toolbar-dropdown ui-topbar-sheet',\n          fill: function(box) { box.appendChild(menu); },\n          onOpen: function() { setOpenTopbarMenu(closeMenu); },\n          onClose: function() { clearOpenTopbarMenu(closeMenu); }});",
	} {
		if !strings.Contains(agent, want) {
			t.Errorf("a top-bar menu is not a dropdown keeping its rows and the phone sheet: %q", want)
		}
	}
	// Nothing but the dropdown itself places a menu by hand any more.
	for _, f := range []string{"10_basics.js", "20_chat_panel.js", "30_agent_loop_panel.js", "40_pipeline_panel.js", "70_misc.js", "71_notice_bell.js", "99_epilogue.js"} {
		if strings.Contains(readRuntimeFile(t, f), "uiAnchorMenu(") {
			t.Errorf("%s still places a menu with uiAnchorMenu instead of being a uiDropdown", f)
		}
	}
	if strings.Contains(runtimeCSS, ".ui-toolbar-menu") || strings.Contains(runtimeCSS, ".ui-chat-tools-popover") {
		t.Error("the stylesheet still draws a menu the dropdown replaced")
	}
	pl := readRuntimeFile(t, "40_pipeline_panel.js")
	if strings.Contains(pl, "prefillMenu.style.display") || strings.Contains(pl, "ui-pl-prefill-item") {
		t.Error("the suggestions are still shown, hidden or drawn by hand")
	}
}
