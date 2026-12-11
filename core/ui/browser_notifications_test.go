package ui

// Whether a browser tells the person something is waiting is their choice,
// kept in that browser: a switch, and a one-time offer on what waits, either
// answer remembered. Off stops notifications even with the browser's
// permission, which a page can never take back.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBrowserNotificationsAreTheirsToTurnOnAndOff(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not available")
	}
	src := readRuntimeFile(t, "71_notice_bell.js")
	i := strings.Index(src, "  var uiWaiting = {};")
	j := strings.Index(src, "  // ui_browser_notifications is the switch")
	if i < 0 || j < 0 || j < i {
		t.Fatal("could not bound the waiting code")
	}
	harness := `
var store = {};
var sent = [];
var asked = 0;
var answer = 'granted';
global.window = {localStorage: {
  getItem: function(k) { return k in store ? store[k] : null; },
  setItem: function(k, v) { store[k] = String(v); }}};
global.document = {hidden: true, title: 'Chat'};
function Notification(title, opts) { sent.push(opts.body); }
Notification.permission = 'default';
Notification.requestPermission = function() { asked++; Notification.permission = answer; return Promise.resolve(answer); };
global.Notification = Notification;
` + src[i:j] + `
function check(c, m) { if (!c) throw new Error(m); }
(async function() {
  // Never asked: the offer stands, and nothing is sent.
  check(window.uiWaitingCanAsk(), 'a browser never asked is not offered the choice');
  window.uiWaitingStart('a', 'one'); window.uiWaitingEnd('a');
  check(sent.length === 0, 'sent before the person turned it on');

  // Not now: remembered, not offered again, the browser not asked.
  window.uiWaitingSetNotify(false);
  check(!window.uiWaitingCanAsk(), 'Not now was not remembered');
  check(asked === 0, 'Not now asked the browser');
  check(window.uiWaitingNotifyState() === 'off', 'Not now is not off');

  // Turned on: the browser asked once, and then it tells them.
  var state = await new Promise(function(r) { window.uiWaitingSetNotify(true, r); });
  check(asked === 1 && state === 'on', 'turning it on: asked ' + asked + ', state ' + state);
  window.uiWaitingStart('b', 'two'); window.uiWaitingEnd('b');
  check(sent.length === 1 && sent[0] === 'two', 'nothing sent once on: ' + sent);

  // Off again: nothing sent though the browser still allows it.
  window.uiWaitingSetNotify(false);
  window.uiWaitingStart('c', 'three'); window.uiWaitingEnd('c');
  check(sent.length === 1, 'sent while switched off');
  check(window.uiWaitingNotifyState() === 'off', 'off with permission is not off');

  // On again needs no second ask.
  window.uiWaitingSetNotify(true);
  check(asked === 1 && window.uiWaitingNotifyState() === 'on', 'on again asked the browser again');

  // A browser that blocks: blocked, whatever was chosen, and nothing sent.
  Notification.permission = 'denied';
  check(window.uiWaitingNotifyState() === 'blocked', 'a blocking browser reads as ' + window.uiWaitingNotifyState());
  window.uiWaitingStart('d', 'four'); window.uiWaitingEnd('d');
  check(sent.length === 1, 'sent where the browser blocks it');
  console.log('ok');
})().catch(function(e) { console.error(e.message); process.exit(1); });
`
	tmp := filepath.Join(t.TempDir(), "notify.js")
	if err := os.WriteFile(tmp, []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("node", tmp).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("%v\n%s", err, out)
	}
}

// The card offers the choice as a switch, either way an answer, and the
// standing switch is a region a page places.
func TestTheWaitingCardOffersTheChoiceOnce(t *testing.T) {
	card := readRuntimeFile(t, "30_agent_loop_panel.js")
	for _, want := range []string{"window.uiWaitingCanAsk()", "class: 'ui-switch ui-switch-sm'", "window.uiWaitingSetNotify(notifySwitch.checked", "notifySwitch.checked = state === 'on'", ".ui-agent-confirm-notify"} {
		if !strings.Contains(card, want) {
			t.Errorf("the approval card's offer lacks %s", want)
		}
	}
	if strings.Contains(card, "'Not now'") || strings.Contains(card, "'Turn on'") {
		t.Error("the card still offers buttons where a switch belongs")
	}
	bell := readRuntimeFile(t, "71_notice_bell.js")
	if !strings.Contains(bell, "uiRegisterClientAction('ui_browser_notifications'") {
		t.Error("the switch's region handler is not registered")
	}
}
