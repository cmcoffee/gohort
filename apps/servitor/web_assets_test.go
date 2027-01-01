package servitor

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Servitor's own dialog takes its layer from the framework's one counter, as
// every other dialog does. Pinned at the stylesheet's z-index, it opened
// UNDER a dialog already open, and one Escape closed the whole stack.
func TestServitorsDialogStacksOnTheSharedLayers(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	i := strings.Index(servitorWebAssets, "    function openModal(")
	if i < 0 {
		t.Fatal("openModal is gone")
	}
	j := strings.Index(servitorWebAssets[i:], "\n    }\n")
	if j < 0 {
		t.Fatal("openModal has no end")
	}
	openModal := servitorWebAssets[i : i+j+6]
	harness := `
function mk(tag) {
  return {tag: tag, style: {}, attrs: {}, kids: [], parent: null,
    setAttribute: function(k, v) { this.attrs[k] = v; },
    appendChild: function(c) { c.parent = this; this.kids.push(c); },
    remove: function() { var p = this.parent; if (p) { p.kids.splice(p.kids.indexOf(this), 1); this.parent = null; } }};
}
var keyListeners = [];
var document = {body: mk('body'),
  addEventListener: function(e, f) { if (e === 'keydown') keyListeners.push(f); },
  removeEventListener: function(e, f) { var k = keyListeners.indexOf(f); if (k >= 0) keyListeners.splice(k, 1); },
  querySelectorAll: function() { return document.body.kids.filter(function(n) { return n.attrs['data-ui-modal']; }); }};
document.activeElement = document.body;
function el(tag, attrs, kids) {
  var n = mk(tag);
  for (var k in (attrs || {})) n[k] = attrs[k];
  (kids || []).forEach(function(c) { if (typeof c !== 'string') n.appendChild(c); });
  return n;
}
// The framework's counter, as the prelude has it.
var depth = 0;
var window = {
  uiNextModalZ: function() { depth++; return 1000 + depth * 10; },
  uiReleaseModalZ: function() { if (depth > 0) depth--; },
};
var now = 0;
Date.now = function() { return now; };
function esc() { now += 1000; keyListeners.slice().forEach(function(f) { f({key: 'Escape', stopPropagation: function() {}}); }); }
` + openModal + `
var out = [];
// A framework dialog already open, as a picker or confirm would be.
var other = mk('div');
other.setAttribute('data-ui-modal', '1');
other.style.zIndex = String(window.uiNextModalZ());
document.body.appendChild(other);
var a = openModal('First', mk('div'));
var overlays = function() { return document.querySelectorAll(); };
var top = overlays()[overlays().length - 1];
out.push('above the open dialog: ' + (Number(top.style.zIndex) > Number(other.style.zIndex)));
var b = openModal('Second', mk('div'));
out.push('open: ' + overlays().length);
esc();
out.push('after one Escape: ' + overlays().length);
out.push('the first still open: ' + (overlays().indexOf(top) >= 0));
a.close(); a.close();
out.push('layers given back: ' + depth);
console.log(out.join('\n'));
`
	dir := t.TempDir()
	f := filepath.Join(dir, "h.js")
	if err := os.WriteFile(f, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := exec.Command(node, f).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, got)
	}
	want := strings.Join([]string{
		"above the open dialog: true",
		"open: 3",
		"after one Escape: 2",
		"the first still open: true",
		"layers given back: 1",
	}, "\n")
	if strings.TrimSpace(string(got)) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}
