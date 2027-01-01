package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The live pill's menu is one list of everyone's running work, as the server
// masked it. "You" is on the rows the server says the viewer started (you),
// and the note that the details are the owner's is under the list whatever
// is in it, even nothing.
func TestTheLiveMenuSaysWhoseJobsAreWhose(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "99_epilogue.js")
	fn := func(name string) string {
		i := strings.Index(src, "function "+name+"(")
		if i < 0 {
			t.Fatalf("%s is gone", name)
		}
		j := strings.Index(src[i:], "\n      }\n")
		if j < 0 {
			t.Fatalf("%s has no end", name)
		}
		return src[i : i+j+8]
	}
	harness := `
function el(tag, attrs, kids) {
  var n = {tag: tag, cls: (attrs && attrs.class) || '', kids: [], text: '', listeners: {},
    appendChild: function(c) { this.kids.push(c); }, addEventListener: function(e, f) { this.listeners[e] = f; }};
  (kids || []).forEach(function(k) { if (typeof k === 'string') n.text += k; else n.kids.push(k); });
  return n;
}
var liveMenu = {kids: [], appendChild: function(c) { this.kids.push(c); }};
Object.defineProperty(liveMenu, 'innerHTML', {set: function() { this.kids = []; }});
var cfg = {}, liveItems = [];
function liveHref(it) { return it.href || '#'; }
function refreshLive() {}
` + fn("renderLiveMenu") + "\n" + fn("renderLiveRow") + `
function read() {
  return liveMenu.kids.map(function(k) {
    if (k.cls.indexOf('ui-live-item') === 0) {
      var you = k.kids.some(function(c) { return c.cls === 'ui-live-you' && c.text === 'You'; });
      return 'row:' + k.kids.filter(function(c) { return c.cls === 'ui-live-label'; })[0].text + (you ? '+You' : '');
    }
    if (k.cls === 'ui-live-foot') return 'foot:' + k.text;
    return k.cls + ':' + k.text;
  }).join(' | ');
}
function check(got, want) { if (got !== want) { console.log('got  ' + got + '\nwant ' + want); process.exit(1); } }

var foot = 'foot:* Job details are private and limited to owner.';
liveItems = [{id: 'a', you: true, topic: 'my question', app: 'helper'}, {id: 'c', topic: 'Tax helper - cy', app: 'Tax helper'}, {id: 'p', topic: 'Peer studio - running a model', app: 'Peer'}];
renderLiveMenu();
check(read(), 'row:my question+You | row:Tax helper - cy | row:Peer studio - running a model | ' + foot);

liveItems = [];
renderLiveMenu();
check(read(), 'ui-live-empty:No active sessions. | ' + foot);
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "live_menu.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("live menu:\n%s", out)
	}
}

// A plain click on a live row opens the work in the panel the dashboard
// opens it in, under the row's label and with the server's "Go to", and
// closes the menu. A modified click, a row with nowhere to go and a row that
// is this very page are left to the link.
func TestALiveRowOpensInTheDashboardsPanel(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	src := readRuntimeFile(t, "99_epilogue.js")
	fn := func(name string) string {
		i := strings.Index(src, "function "+name+"(")
		if i < 0 {
			t.Fatalf("%s is gone", name)
		}
		j := strings.Index(src[i:], "\n      }\n")
		if j < 0 {
			t.Fatalf("%s has no end", name)
		}
		return src[i : i+j+8]
	}
	harness := `
function el(tag, attrs, kids) {
  var n = {tag: tag, cls: (attrs && attrs.class) || '', kids: [], text: '', listeners: {},
    appendChild: function(c) { this.kids.push(c); }, addEventListener: function(e, f) { this.listeners[e] = f; }};
  (kids || []).forEach(function(k) { if (typeof k === 'string') n.text += k; else n.kids.push(k); });
  return n;
}
var liveMenu = {kids: [], appendChild: function(c) { this.kids.push(c); }};
var cfg = {live_url: ''};
var location = {href: 'https://g.test/agents/chat?id=here', origin: 'https://g.test', pathname: '/agents/chat', search: '?id=here'};
var opened = [], closed = 0;
var window = {uiOpenPanel: function(o) { opened.push(o); }};
function closeLiveMenu() { closed++; }
function liveHref(it) { return it.href || cfg.live_url || '#'; }
function refreshLive() {}
function uiTimeMark() { return {}; }
` + fn("renderLiveRow") + "\n" + fn("openLiveRow") + "\n" + fn("liveRowIsHere") + `
function fail(msg) { console.log(msg); process.exit(1); }
function click(it, ev) {
  liveMenu.kids = [];
  renderLiveRow(it);
  var row = liveMenu.kids[0], prevented = false;
  ev = Object.assign({button: 0, preventDefault: function() { prevented = true; }}, ev || {});
  opened = []; closed = 0;
  row.listeners.click(ev);
  return prevented;
}

if (!click({topic: 'my run', href: '/agents/runs?id=r1', goto: '/agents/chat?id=a1', goto_label: 'Go to helper'})) fail('a plain click took the link');
if (opened.length !== 1 || closed !== 1) fail('the panel did not open, or the menu stayed: ' + JSON.stringify(opened) + ' closed ' + closed);
var o = opened[0];
if (o.url !== '/agents/runs?id=r1' || o.title !== 'my run' || !o.item || !o.go || o.go.url !== '/agents/chat?id=a1' || o.go.label !== 'Go to helper') fail('panel options: ' + JSON.stringify(o));

click({topic: 'theirs', href: '/work/view?id=w2'});
if (opened.length !== 1 || opened[0].go !== null) fail('a row with no goto got a Go to: ' + JSON.stringify(opened));

['metaKey', 'ctrlKey', 'shiftKey', 'altKey'].forEach(function(k) {
  var ev = {}; ev[k] = true;
  if (click({topic: 'x', href: '/agents/runs?id=r1'}, ev) || opened.length) fail('a ' + k + ' click opened the panel');
});
if (click({topic: 'x', href: '/agents/runs?id=r1'}, {button: 1}) || opened.length) fail('a middle click opened the panel');
if (click({topic: 'x'}) || opened.length) fail('a row with nowhere to go opened the panel');
if (click({topic: 'x', href: '/agents/chat?id=here'}) || opened.length) fail('the page already open opened over itself');
if (!click({topic: 'x', href: '/agents/chat?id=other'}) || opened.length !== 1) fail('another conversation on this page did not open in the panel');
window.uiOpenPanel = null;
if (click({topic: 'x', href: '/agents/runs?id=r1'}) || closed) fail('a page without the panel lost its link');
console.log('OK');
`
	tmp := filepath.Join(t.TempDir(), "live_row_panel.js")
	if err := os.WriteFile(tmp, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("live row panel:\n%s", out)
	}
}
