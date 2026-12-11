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
