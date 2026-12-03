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

// Placement lives in the helper. A stylesheet offset fights the inline value,
// and one that wins on a single axis stretches the menu across the viewport —
// which is what .ui-chat-new-wrap's right:0 would have done once left became
// inline.
func TestTheStylesheetDoesNotPlaceTheSideMenu(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("assets", "runtime.css"))
	if err != nil {
		t.Fatalf("reading runtime.css: %v", err)
	}
	css := string(b)
	i := strings.Index(css, ".ui-side-menu {")
	if i < 0 {
		t.Fatal(".ui-side-menu is gone from runtime.css")
	}
	rule := css[i : i+strings.Index(css[i:], "}")]
	for _, prop := range []string{"position:", "top:", "left:", "right:", "z-index:"} {
		if strings.Contains(rule, prop) {
			t.Errorf(".ui-side-menu sets %s — placement belongs to uiAnchorMenu, and a half-won offset stretches the menu", prop)
		}
	}
	if strings.Contains(css, ".ui-chat-new-wrap .ui-side-menu { left: auto; right: 0; }") {
		t.Error("the right-edge override is back; it fights the inline left and stretches the menu edge to edge")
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

// uiActionMenu is the ⚙'s menu when an app has more than one kind of setting:
// each item runs its client action or goes to its page, and the button opens
// and closes it.
func TestAnActionMenuRunsWhatItsItemsName(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "00_prelude.js")
	var fns []string
	for _, name := range []string{"uiAnchorMenu", "uiActionMenu"} {
		i := strings.Index(src, "window."+name+" = function(")
		if i < 0 {
			t.Fatalf("%s is gone", name)
		}
		end := strings.Index(src[i:], "\n  };")
		if end < 0 {
			t.Fatalf("could not bound %s", name)
		}
		fns = append(fns, src[i:i+end+len("\n  };")])
	}
	harness := `
function node(tag) {
  var n = {tag: tag, style: {}, kids: [], on: {}, offsetWidth: 150, offsetHeight: 60,
    appendChild: function(k) { this.kids.push(k); k.parent = this; },
    addEventListener: function(ev, fn) { this.on[ev] = fn; },
    contains: function(x) { for (; x; x = x.parent) if (x === this) return true; return false; },
    getBoundingClientRect: function() { return {left: 20, right: 46, top: 30, bottom: 60}; }};
  Object.defineProperty(n, 'textContent', {set: function(v) { this.kids = []; this.text = v; }, get: function() { return this.text; }});
  return n;
}
var docClick = null, ran = null;
global.window = {innerWidth: 800, innerHeight: 600, addEventListener: function() {},
  location: {href: '/app/'},
  UIClientActions: {open_rules: function(ctx) { ran = ctx; }}};
global.document = {body: node('body'), createElement: node,
  addEventListener: function(ev, fn) { if (ev === 'click') docClick = fn; }};
` + strings.Join(fns, "\n") + `
var gear = node('a');
var items = [{label: 'Rules', action: 'open_rules', title: 'House style'}, {label: 'Agent settings', url: 'chat/settings'}];
window.uiActionMenu(gear, items);
var menu = gear._uiActionMenu.menu;
if (menu.style.display !== 'block') throw new Error('the menu did not open');
if (menu.kids.length !== 2 || menu.kids[0].text !== 'Rules' || menu.kids[0].title !== 'House style') throw new Error('items wrong');

// A click on the gear itself is not a click elsewhere.
docClick({target: gear});
if (menu.style.display !== 'block') throw new Error('the click that opened it closed it');

menu.kids[0].on.click();
if (!ran || ran.button !== gear || ran.item !== items[0]) throw new Error('the action did not run with its button');
if (menu.style.display !== 'none') throw new Error('running an item left the menu open');

window.uiActionMenu(gear, items);
if (menu.kids.length !== 2) throw new Error('reopening doubled the items: ' + menu.kids.length);
menu.kids[1].on.click();
if (window.location.href !== 'chat/settings') throw new Error('the link did not go: ' + window.location.href);

window.uiActionMenu(gear, items);
window.uiActionMenu(gear, items);
if (menu.style.display !== 'none') throw new Error('a second click on the gear did not close it');

window.uiActionMenu(gear, items);
docClick({target: document.body});
if (menu.style.display !== 'none') throw new Error('a click elsewhere did not close it');
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "action_menu.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("uiActionMenu:\n%s", out)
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
