package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A row action with Line 2 leads the row's second line, under the name and
// ahead of that line's text, outside the text's muted wrap so a control is
// never dimmed; it is no longer among the buttons at the row's end. A row
// whose Line 2 actions all hide (OnlyIf) keeps the layout it had, and a Cards
// table ignores Line.
func TestARowActionCanLeadTheSecondLine(t *testing.T) {
	if raw, _ := json.Marshal(RowAction{Type: "segmented", Line: 2}); !strings.Contains(string(raw), `"line":2`) {
		t.Fatalf("line is not on the wire: %s", raw)
	}
	if raw, _ := json.Marshal(RowAction{Type: "button"}); strings.Contains(string(raw), `"line"`) {
		t.Errorf("an action with no Line carries one: %s", raw)
	}
	src := readRuntimeFile(t, "10_basics.js")
	if !strings.Contains(src, "if (!cfg.cards && Number(act.line) === 2) return; // on the second line") {
		t.Error("a Line 2 action is still drawn among the row's end buttons")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	start, end := strings.Index(src, "        var lineActs = null;"), strings.Index(src, "        } else row.appendChild(cellsWrap);")
	if start < 0 || end < start {
		t.Fatal("the second line's build is not found")
	}
	harness := `
function el(tag, opts, kids) {
  return {cls: (opts && opts['class']) || '', kids: (kids || []).slice(), childNodes: [],
    appendChild: function(k) { this.kids.push(k); this.childNodes.push(k); return k; }};
}
function appendAction(parent, act) {
  if (act.only_if && !rec[act.only_if]) return;
  parent.appendChild({cls: 'act:' + act.label, kids: []});
}
function shape(n) { return n.cls + (n.kids.length ? '[' + n.kids.map(shape).join(' ') + ']' : ''); }
var rec, rowKey = 'name';
function build(cfg, r, withText) {
  rec = r;
  var row = el('div', {'class': 'row'});
  var cellsWrap = el('div', {'class': 'cells'});
  var secondLine = withText ? el('div', {'class': 'text2'}) : null;
` + src[start:end] + `
  } else row.appendChild(cellsWrap);
  return shape(row);
}
function want(got, exp, why) { if (got !== exp) { console.log('FAIL ' + why + ': ' + got); process.exitCode = 1; } }
var acts = [{label: 'role', line: 2}, {label: 'uses', line: 2, only_if: 'both'}, {label: 'Settings'}, {label: 'lead', leading: true, line: 2}];
want(build({row_actions: acts}, {both: true}, true),
  'row[ui-row-lines[cells ui-row-line-2[ui-row-line-actions[act:role act:uses] text2]]]', 'line 2 actions lead the text');
want(build({row_actions: acts}, {both: false}, false),
  'row[ui-row-lines[cells ui-row-line-2[ui-row-line-actions[act:role]]]]', 'a row with no second-line text still gets the line');
want(build({row_actions: [{label: 'uses', line: 2, only_if: 'both'}]}, {both: false}, true),
  'row[ui-row-lines[cells text2]]', 'all hidden: the line as it was');
want(build({row_actions: [{label: 'uses', line: 2, only_if: 'both'}]}, {both: false}, false),
  'row[cells]', 'all hidden, no text: one line');
want(build({cards: 'list', row_actions: acts}, {both: true}, true),
  'row[ui-row-lines[cells text2]]', 'a card ignores Line');
if (!process.exitCode) console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "line2.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the second line's actions:\n%s", out)
	}
	if css := readRuntimeCSSForTest(t); !strings.Contains(css, ".ui-row-line-2 {") || !strings.Contains(css, ".ui-row-line-actions {") {
		t.Error("the second line's actions have no layout")
	}
}

// On a phone a table row's buttons are one line; where they do not fit, the
// last ones fold into one More menu, a group's actions flattened into it, so
// none is cut off at the edge. A wide screen folds against the row's own
// width: all of them where they fit, and More where they would run past the
// row's edge. A row that fits is left as it was.
func TestARowFoldsTheButtonsThatDoNotFitIntoMore(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "10_basics.js")
	start := strings.Index(src, "        var actionGroups = {}, actionGroupOrder = [];")
	endMark := "          actionsWrap.style.flexWrap = '';\n        };\n"
	end := strings.Index(src, endMark)
	if start < 0 || end < start {
		t.Fatal("the row's button layout is not found")
	}
	if !strings.Contains(src, "acts.forEach(function(a) { a.style.minWidth = ''; if (a._uiFit) a._uiFit(phone); });") {
		t.Error("rows are not fitted after a render or a resize")
	}
	harness := `
var wrapW = 0, roomW = 1000;
function rowRoom() { return roomW; }
var actionsWrap = {kids: [], style: {}, get firstChild() { return this.kids[0]; },
  removeChild: function(k) { this.kids.splice(this.kids.indexOf(k), 1); },
  get scrollWidth() { return this.kids.reduce(function(a, k) { return a + k.w; }, 0); },
  get clientWidth() { return wrapW; }};
var rec = {}, rowKey = 'name', row = {};
function opensFromColumn() { return false; }
function appendAction(parent, act) { if (act.only_if && !rec[act.only_if]) return; parent.kids.push({label: act.label, w: 100}); }
function appendActionMenu(parent, group, items) { parent.kids.push({label: group + '[' + items.map(function(it){ return it.act.label; }).join(',') + ']', w: 90}); }
function shown() { return actionsWrap.kids.map(function(k){ return k.label; }).join(' '); }
function want(got, exp, why) { if (got !== exp) { console.log('FAIL ' + why + ': ' + got); process.exitCode = 1; } }
var cfg = {row_actions: [{label: 'Update'}, {label: 'Settings'}, {label: 'Test'},
  {label: 'Edit setup', group: 'Advanced'}, {label: 'Fix', group: 'Advanced'}, {label: 'Lead', leading: true}]};
` + src[start:end+len(endMark)] + `
want(shown(), 'Update Settings Test Advanced[Edit setup,Fix]', 'drawn whole at first');
wrapW = 1000; actionsWrap._uiFit(true);
want(shown(), 'Update Settings Test Advanced[Edit setup,Fix]', 'a phone row that fits is left as it is');
wrapW = 300; actionsWrap._uiFit(true);
want(shown(), 'Update Settings More[Test,Edit setup,Fix]', 'what does not fit folds into More, the group flattened');
wrapW = 300; actionsWrap._uiFit(false);
want(shown(), 'Update Settings Test Advanced[Edit setup,Fix]', 'a wide screen shows them all again');
roomW = 300; actionsWrap._uiFit(false);
want(shown(), 'Update Settings More[Test,Edit setup,Fix]', 'a wide row folds what would run past its edge');
want(actionsWrap.style.flexWrap, '', 'the row is left free to wrap after measuring');
roomW = 1000; actionsWrap._uiFit(false);
want(shown(), 'Update Settings Test Advanced[Edit setup,Fix]', 'given room again, a wide row shows them all');
wrapW = 50; actionsWrap._uiFit(true);
want(shown(), 'More[Update,Settings,Test,Edit setup,Fix]', 'at the narrowest, everything is under More');
if (!process.exitCode) console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "fold.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the row's buttons:\n%s", out)
	}
}

// At phone width a row's cells wrap and show their text in full, and so does
// its second line: its two-line cap, kept there, held the cell's height while
// the text ran on over the row's buttons.
func TestTheSecondLineIsNotCappedAtPhoneWidth(t *testing.T) {
	phone := runtimeCSS[strings.Index(runtimeCSS, "@media (max-width: 800px) {\n  .ui-table-row {"):]
	phone = phone[:strings.Index(phone, "\n}\n")]
	if !strings.Contains(phone, ".ui-row-cells-2 > .ui-table-cell { max-height: none; animation: none; }") {
		t.Error("at phone width the second line keeps its cap while its text overflows")
	}
}

// Cards "timeline" lays the rows out as steps down a line. A click on a step
// opens its cut text and another closes it; a click on a button or a link in
// it, or one that ends a text selection, does neither. A step left open stays
// open when the table refreshes and draws its rows again.
func TestATimelineStepOpensOnAClickAndStaysOpen(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	start, end := strings.Index(src, "    var stepsOpen = {};"), strings.Index(src, "    var refreshIndicator = null;")
	rs, re := strings.Index(src, "        // A timeline step the reader opened stays open across a refresh."), strings.Index(src, "        // A fixed row (Table.ReorderFixed)")
	if start < 0 || end < start || rs < 0 || re < rs {
		t.Fatal("the timeline's code is not found")
	}
	css := readRuntimeCSSForTest(t)
	for _, rule := range []string{
		".ui-cards-timeline > .ui-table-row::before",
		".ui-cards-timeline > .ui-table-row::after",
		".ui-cards-timeline > .ui-table-row:last-child::before { display: none; }",
		".ui-table-cards.ui-cards-timeline > .ui-table-row.ui-step-open .ui-row-cells-2 > .ui-table-cell { max-height: none;",
	} {
		if !strings.Contains(css, rule) {
			t.Errorf("the timeline's layout lacks %q", rule)
		}
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	harness := `
function node(tag, parent) {
  var n = {tag: tag, parent: parent, attrs: {}, cls: {},
    classList: {
      add: function(c) { n.cls[c] = true; },
      contains: function(c) { return !!n.cls[c]; },
      toggle: function(c) { n.cls[c] = !n.cls[c]; return n.cls[c]; }},
    setAttribute: function(k, v) { n.attrs[k] = v; },
    getAttribute: function(k) { return k in n.attrs ? n.attrs[k] : null; },
    closest: function(sel) {
      for (var p = n; p; p = p.parent) {
        if (sel === '.ui-table-row' && p.cls['ui-table-row']) return p;
        if (sel !== '.ui-table-row' && /^(a|button|input|select|textarea)$/.test(p.tag)) return p;
      }
      return null;
    }};
  return n;
}
var handler, selection = '';
var listEl = node('div');
listEl.addEventListener = function(type, fn) { if (type === 'click') handler = fn; };
listEl.contains = function(x) { for (var p = x; p; p = p.parent) if (p === listEl) return true; return false; };
var window = {getSelection: function() { return {toString: function() { return selection; }}; }};
function el(tag, opts) { var n = node(tag, listEl); n.cls[opts['class']] = true; return n; }
var cfg = {cards: 'timeline', row_key: '_id'};
` + src[start:end] + `
function draw(rec) {
  var rowKey = rec[cfg.row_key];
  var row = el('div', {'class': 'ui-table-row'});
` + src[rs:re] + `
  return row;
}
function click(target) { handler({target: target}); }
function want(ok, why) { if (!ok) { console.log('FAIL ' + why); process.exitCode = 1; } }
want(listEl.cls['ui-table-cards'] && listEl.cls['ui-cards-timeline'], 'the list is marked as a timeline');
var a = draw({_id: 's1'}), b = draw({_id: 's2'});
click(node('span', a));
want(a.cls['ui-step-open'] && !b.cls['ui-step-open'], 'a click opens that step alone');
want(draw({_id: 's1'}).cls['ui-step-open'] && !draw({_id: 's2'}).cls['ui-step-open'], 'an open step stays open when redrawn');
click(node('button', b));
want(!b.cls['ui-step-open'], 'a click on a button in a step leaves it');
selection = 'some words';
click(node('span', b));
want(!b.cls['ui-step-open'], 'ending a selection leaves the step');
selection = '';
a = draw({_id: 's1'});
click(a);
want(!a.cls['ui-step-open'] && !draw({_id: 's1'}).cls['ui-step-open'], 'a second click closes it, and it stays closed');
if (!process.exitCode) console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "timeline.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the timeline:\n%s", out)
	}
}

// An endpoint that takes a switch as two URLs (?action=enable and
// ?action=disable) used to be drawn as an Enable/Disable button pair, the two
// swapping places on every click. A toggle with OffTo posts to PostTo when
// turned on and to OffTo when turned off, with no body, and Invert reads a
// record that stores the off state ("disabled"). The plain toggle still posts
// the field in a body, and either one refreshes the tables that show the same
// records, as a row button does.
func TestARowToggleTakesAnEnableAndADisableURL(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "if (act.type === 'toggle') {")
	j := strings.Index(src, "} else if (act.type === 'select') {")
	if i < 0 || j < i {
		t.Fatal("the toggle row action is not found")
	}
	block := src[i:j] + "}"
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	harness := `
var posts = [], invalidated = [], redraws = 0;
var window = { uiInvalidate: function(s) { invalidated.push(s); } };
var cfg = { source: 'api/things' };
function el(tag, attrs, kids) {
  return { tag: tag, attrs: attrs || {}, kids: kids || [], checked: false, on: {},
    addEventListener: function(n, f) { this.on[n] = f; },
    appendChild: function(c) { this.kids.push(c); } };
}
function substitute(u, rec) { return u.replace(/\{(\w+)\}/g, function(_, k) { return rec[k]; }); }
function fetchJSON(url, opts) { posts.push({ url: url, opts: opts }); return Promise.resolve({}); }
function renderRows() { redraws++; }
function reload() {}
function showToast(m) { throw new Error('toast: ' + m); }
function appendAction(parent, act, rec) {
` + block + `
}
function fail(m) { console.log('FAIL ' + m); process.exit(1); }
(async function() {
  // A switch over a "disabled" record, with two URLs.
  var rec = { name: 'k1', disabled: true }, parent = el('td');
  var act = { type: 'toggle', field: 'disabled', invert: true, method: 'POST',
    post_to: 'api/x?action=enable&name={name}', off_to: 'api/x?action=disable&name={name}' };
  appendAction(parent, act, rec);
  var sw = parent.kids[0];
  if (sw.checked !== false) fail('a disabled row shows on');
  sw.checked = true; sw.on.change(); await new Promise(setImmediate);
  if (posts[0].url !== 'api/x?action=enable&name=k1' || posts[0].opts.body !== undefined) fail('on: ' + JSON.stringify(posts[0]));
  if (rec.disabled !== false) fail('on did not clear disabled');
  sw.checked = false; sw.on.change(); await new Promise(setImmediate);
  if (posts[1].url !== 'api/x?action=disable&name=k1') fail('off: ' + JSON.stringify(posts[1]));
  if (rec.disabled !== true) fail('off did not set disabled');
  if (invalidated.indexOf('api/things') < 0) fail('the tables on the same source were not refreshed');
  if (redraws < 2) fail('the row was not redrawn');
  // The plain toggle: the field in a body, to the one URL.
  posts = [];
  var rec2 = { username: 'u1', admin: false }, p2 = el('td');
  appendAction(p2, { type: 'toggle', field: 'admin', post_to: 'api/users/{username}', method: 'PUT' }, rec2);
  var sw2 = p2.kids[0];
  sw2.checked = true; sw2.on.change(); await new Promise(setImmediate);
  if (posts[0].url !== 'api/users/u1' || posts[0].opts.body !== '{"admin":true}' || posts[0].opts.method !== 'PUT') fail('plain: ' + JSON.stringify(posts[0]));
  if (rec2.admin !== true) fail('plain did not set the field');
  console.log('OK');
})().catch(function(e) { fail(e.message); });
`
	tmp := filepath.Join(t.TempDir(), "toggle_urls.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the toggle:\n%s", out)
	}
	raw, err := json.Marshal(RowAction{Type: "toggle", Field: "disabled", Invert: true, PostTo: "a", OffTo: "b"})
	if err != nil || !strings.Contains(string(raw), `"off_to":"b"`) || !strings.Contains(string(raw), `"invert":true`) {
		t.Fatalf("marshalled as %s", raw)
	}
}

// Every switch is drawn small, the size a pipeline form's was: beside a form
// row's text or a table row's buttons, the phone-sized one was the largest
// thing on the line. An invisible margin keeps the tap a finger wide.
func TestASwitchIsDrawnSmallAndTappedLarge(t *testing.T) {
	css := readRuntimeCSSForTest(t)
	for _, rule := range []string{
		"width: 34px; height: 20px; border-radius: 999px;",
		".ui-switch::after { content: ''; position: absolute; inset: -12px -6px; }",
		".ui-switch:checked::before { transform: translateX(14px); }",
	} {
		if !strings.Contains(css, rule) {
			t.Errorf("the switch lacks %q", rule)
		}
	}
	if strings.Contains(css, "width: 44px; height: 26px;") {
		t.Error("a phone-sized switch is still drawn")
	}
}

// A row's switches come first among its actions, whatever order the app gave
// them in: a switch put where the buttons it replaced had been sat first in
// one table and after Edit, or under More, in the next.
func TestARowsSwitchesComeFirst(t *testing.T) {
	src := readRuntimeFile(t, "10_basics.js")
	i := strings.Index(src, "    if (cfg.row_actions && cfg.row_actions.length) {\n      var switchesFirst")
	if i < 0 {
		t.Fatal("the switches-first ordering is not found")
	}
	j := strings.Index(src[i:], "    var listEl = ")
	if j < 0 {
		t.Fatal("the end of the ordering is not found")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	harness := `
var cfg = { row_actions: [
  { type: 'expand', label: 'Edit' }, { type: 'button', label: 'Confirm' },
  { type: 'toggle', field: 'disabled' }, { type: 'button', label: 'Delete' },
  { type: 'toggle', field: 'admin', group: 'More' } ] };
` + src[i:i+j] + `
var got = cfg.row_actions.map(function(a) { return a.label || a.field; }).join(',');
if (got !== 'disabled,admin,Edit,Confirm,Delete') { console.log('FAIL ' + got); process.exit(1); }
if (cfg.row_actions[1].group !== 'More') { console.log('FAIL a switch lost its group'); process.exit(1); }
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "switches_first.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the order:\n%s", out)
	}
}

// A table's rows share one width for their buttons so their columns line up,
// and that width is never more than a row has: it was the widest row's, and a
// row of eight buttons gave every row a button area wider than the row, so
// they all ran past its edge. On a wide screen a row's switch holds the left
// of that area, so the switches of a table line up down it.
func TestRowButtonsNeverTakeMoreThanTheRow(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "10_basics.js")
	lift := func(start string) string {
		i := strings.Index(src, start)
		if i < 0 {
			t.Fatalf("%q is gone", start)
		}
		j := strings.Index(src[i:], "\n    }\n")
		return src[i : i+j+7]
	}
	harness := `
var window = {matchMedia: function(q) { return {matches: q.indexOf('min-width') >= 0}; },
  getComputedStyle: function() { return {paddingLeft: '10px', paddingRight: '10px'}; },
  addEventListener: function() {}};
function mk(w, rowW) { return {style: {}, getBoundingClientRect: function() { return {width: w}; }, parentNode: {clientWidth: rowW}}; }
var acts = [mk(200, 600), mk(900, 600), mk(120, 600)];
var list = {querySelectorAll: function() { return acts; }};
` + lift("    function rowRoom(row) {") + lift("    function alignRowActions(list) {") + `
alignRowActions(list);
var bad = acts.filter(function(a) { return a.style.minWidth !== '580px'; });
if (bad.length) { console.log('FAIL widths: ' + acts.map(function(a){ return a.style.minWidth; }).join(',')); process.exitCode = 1; }
acts = [mk(200, 600), mk(300, 600)];
alignRowActions(list);
if (acts[0].style.minWidth !== '300px') { console.log('FAIL a width that fits is the widest row\'s: ' + acts[0].style.minWidth); process.exitCode = 1; }
if (!process.exitCode) console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "align.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("node", tmp).CombinedOutput(); err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("the rows' button width:\n%s", out)
	}
	css := readRuntimeCSSForTest(t)
	if !strings.Contains(css, ".ui-row-actions > :is(.ui-switch, .ui-row-toggle-pair):first-child { margin-right: auto; }") {
		t.Error("a row's switch does not hold the left of its buttons")
	}
}

// A value that opens its own setting (Col.Opens): the column names a modal
// row action (or a client one, which the app draws), the value becomes the way into it (a blank one reads Empty, so
// the way in is there before anything is set), and the action is not drawn
// as a button as well. Where the action is left out for a row, the value is
// plain text.
func TestAValueOpensItsOwnSetting(t *testing.T) {
	raw, _ := json.Marshal(Col{Field: "agents", Opens: "Agents", Empty: "None, choose"})
	if !strings.Contains(string(raw), `"opens":"Agents"`) || !strings.Contains(string(raw), `"empty":"None, choose"`) {
		t.Fatalf("opens/empty are not on the wire: %s", raw)
	}
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "10_basics.js"))
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	for what, want := range map[string]string{
		"the opened action is not a button":        "      if (opensFromColumn(act)) return;\n",
		"nor folded under More":                    "if (opensFromColumn(act)) return; // its column opens it",
		"a client action opens too":                "return kind === 'modal' || (kind === 'button' && client);",
		"the value runs a client action":           "if (typeof fn === 'function') fn({record: rec, button: ob, reload: function(){ reload(true); }});",
		"a blank value still offers the way in":    "(col.empty || 'None')",
		"the value opens the action's dialog":      "openRowModal(opener, rec);",
		"an action left out for a row leaves text": "if (opener && ((opener.only_if && !lookup(rec, opener.only_if)) || (opener.hide_if && lookup(rec, opener.hide_if)))) opener = null;",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("%s: %q is gone", what, want)
		}
	}
}

// A modal row action's dialog can be titled by its row ("{name}"), filled as
// text: substitute URL-encodes, which titled a part "Reset%20all".
func TestAModalIsTitledByItsRow(t *testing.T) {
	raw, _ := json.Marshal(RowAction{Type: "modal", Label: "Read", Title: "{name}"})
	if !strings.Contains(string(raw), `"title":"{name}"`) {
		t.Fatalf("title is not on the wire: %s", raw)
	}
	b, err := os.ReadFile(filepath.Join("assets", "runtime", "10_basics.js"))
	if err != nil {
		t.Fatal(err)
	}
	js := string(b)
	i := strings.Index(js, "    function openRowModal(act, rec) {")
	if i < 0 {
		t.Fatal("no openRowModal")
	}
	body := js[i : i+700]
	if !strings.Contains(body, "act.title ? act.title.replace(") || strings.Contains(body, "substitute(act.title") {
		t.Error("the title is not filled as plain text from the row")
	}
	if !strings.Contains(body, "title: title || act.label") {
		t.Error("an untitled modal no longer falls back to its label")
	}
}
