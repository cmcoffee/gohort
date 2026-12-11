package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The live pill's menu has two parts: Your jobs, the viewer's own rows, and
// Other jobs, the rows that are not theirs plus the server's tally of
// everyone else's work. Whose a row is comes from the server (mine); the
// menu draws what it is told, under the right heading.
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
var cfg = {}, liveItems = [], liveOthers = null;
function liveHref(it) { return it.href || '#'; }
function refreshLive() {}
` + fn("renderLiveMenu") + "\n" + fn("renderLiveRow") + `
function read() {
  return liveMenu.kids.map(function(k) {
    if (k.cls === 'ui-live-head') return '#' + k.text;
    if (k.cls.indexOf('ui-live-item') === 0) return 'row:' + k.kids.filter(function(c) { return c.cls === 'ui-live-label'; })[0].text;
    if (k.cls === 'ui-live-tally') return 'tally:' + k.text;
    if (k.cls === 'ui-live-note') return 'note';
    return k.cls + ':' + k.text;
  }).join(' | ');
}
function check(got, want) { if (got !== want) { console.log('got  ' + got + '\nwant ' + want); process.exit(1); } }

liveItems = [{id: 'a', mine: true, topic: 'my question', app: 'helper'}, {id: 'p', topic: 'Peer studio - running a model', app: 'Peer'}];
liveOthers = {id: 'others', topic: '1 user · 2 agents', status: 'Only counts.', others: {users: 1, agents: 2}};
renderLiveMenu();
check(read(), '#Your jobs | row:my question | #Other jobs | row:Peer studio - running a model | tally:1 user · 2 agents | note');

liveItems = [];
renderLiveMenu();
check(read(), '#Your jobs | ui-live-empty:Nothing of yours is running. | #Other jobs | tally:1 user · 2 agents | note');

liveItems = [{id: 'a', mine: true, topic: 'my question'}];
liveOthers = null;
renderLiveMenu();
check(read(), '#Your jobs | row:my question');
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
	// The tally entry is taken out before anything counts rows or reports
	// work starting and ending: it is not a job of anyone's.
	refresh := fn("refreshLive")
	if strings.Index(refresh, "it.others") < 0 || strings.Index(refresh, "it.others") > strings.Index(refresh, "noteLiveChange(items)") {
		t.Error("the tally entry must be set aside before the rows are read")
	}
}
