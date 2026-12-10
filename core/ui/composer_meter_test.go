package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// On a phone, and in a chat as narrow as one, the status meter beside Send is
// hidden: kept on one line, it pushed Send to a line of its own.
func TestTheComposerMeterIsHiddenWhenNarrow(t *testing.T) {
	phone := ".ui-agent .ui-agent-meter { display: none; }"
	i := strings.Index(runtimeCSS, phone)
	if i < 0 {
		t.Fatal("no rule hides the meter on a phone")
	}
	before := runtimeCSS[:i]
	if open := strings.LastIndex(before, "@media"); open < 0 || !strings.HasPrefix(before[open:], "@media (max-width: 700px)") || strings.Count(before[open:], "{") <= strings.Count(before[open:], "}") {
		t.Error("the rule hiding the meter is not inside the phone block")
	}
	if !strings.Contains(runtimeCSS, "\n.ui-agent.ui-agent-narrow .ui-agent-meter { display: none; }") {
		t.Error("no rule hides the meter in a narrow chat")
	}
}

// The meter is the person's to switch off, in each browser: on by default,
// off hides every meter through one class on the page's root, on again
// clears it, and a switch flipped in another tab reaches this one.
func TestTheContextMeterIsTheirsToSwitchOff(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "30_agent_loop_panel.js")
	i := strings.Index(src, "  var uiMeterKey = 'ui.agent.meter';")
	j := strings.Index(src, "  // ui_context_meter is the switch")
	if i < 0 || j < 0 || j < i {
		t.Fatal("could not bound the meter preference")
	}
	harness := `
var store = {};
var classes = {};
var onStorage = null;
global.window = {
  localStorage: {
    getItem: function(k) { return k in store ? store[k] : null; },
    setItem: function(k, v) { store[k] = String(v); },
    removeItem: function(k) { delete store[k]; }},
  addEventListener: function(kind, fn) { if (kind === 'storage') onStorage = fn; }};
global.document = {documentElement: {classList: {toggle: function(c, on) { if (on) classes[c] = true; else delete classes[c]; }}}};
` + src[i:j] + `
function check(c, m) { if (!c) { console.error(m); process.exit(1); } }
check(window.uiContextMeterOn() && !classes['ui-meter-off'], 'not on by default');
window.uiSetContextMeter(false);
check(!window.uiContextMeterOn() && classes['ui-meter-off'] && store['ui.agent.meter'] === 'off', 'off did not hide it');
window.uiSetContextMeter(true);
check(window.uiContextMeterOn() && !classes['ui-meter-off'] && !('ui.agent.meter' in store), 'on again did not clear it');
store['ui.agent.meter'] = 'off';
onStorage({key: 'ui.agent.meter'});
check(classes['ui-meter-off'], 'another tab switching it off did not reach this one');
console.log('ok');
`
	tmp := filepath.Join(t.TempDir(), "meter.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(runtimeCSS, "\n.ui-meter-off .ui-agent-meter { display: none; }") {
		t.Error("no rule hides the meter when it is switched off")
	}
	if !strings.Contains(src, "uiRegisterClientAction('ui_context_meter'") {
		t.Error("the switch's region handler is not registered")
	}
}
