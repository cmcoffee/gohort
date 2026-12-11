package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The page's notifications go through NOTIFY_PATH. Off macOS there are none
// for this app, and every answer says so, sending included: nothing is
// shown that the person did not allow.
func TestNotifyAnswersWhereTheSystemStands(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("on macOS the answer is the person's, not the platform's")
	}
	gp := &gohort_proxy{}
	ask := func(method, body string) map[string]any {
		w := httptest.NewRecorder()
		gp.ServeHTTP(w, httptest.NewRequest(method, NOTIFY_PATH, strings.NewReader(body)))
		var out map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, body, err, w.Body.String())
		}
		return out
	}
	for _, action := range []string{"status", "ask"} {
		if out := ask("POST", `{"action":"`+action+`"}`); out["ok"] != true || out["permission"] != "unsupported" {
			t.Errorf("%s: %v", action, out)
		}
	}
	if out := ask("POST", `{"action":"send","title":"t","body":"b"}`); out["ok"] != false || out["permission"] != "unsupported" {
		t.Errorf("send without permission: %v", out)
	}
	if out := ask("GET", ``); out["ok"] != false {
		t.Errorf("GET: %v", out)
	}
	if out := ask("POST", `{"action":"explode"}`); out["ok"] != false {
		t.Errorf("an unknown action: %v", out)
	}
}

func TestNotifyClipCutsOnACharacter(t *testing.T) {
	if got := notifyClip("  hello\x00  ", 200); got != "hello" {
		t.Errorf("trimmed, NUL dropped: %q", got)
	}
	long := strings.Repeat("é", 150) // 300 bytes
	got := notifyClip(long, 200)
	if len(got) > 200 || !strings.HasSuffix(got, "...") || !strings.HasPrefix(got, "é") {
		t.Errorf("cut to the limit, marked: %d bytes %q", len(got), got)
	}
	if strings.ContainsRune(strings.TrimSuffix(got, "..."), '�') || !json.Valid([]byte(`"`+strings.TrimSuffix(got, "...")+`"`)) {
		t.Errorf("cut inside a character: %q", got)
	}
}

// The shim gives a page with no Notification one that goes through
// NOTIFY_PATH: its permission is the system's, requestPermission asks and
// answers both ways a page may wait (a callback, a promise), and a new
// Notification is sent only once allowed. A page that has its own keeps it.
func TestTheShimGivesThePageNotifications(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	i := strings.Index(popup_shim_js, "(function(){\n// --- desktop notifications ---")
	if i < 0 {
		t.Fatal("the shim's notifications part is gone")
	}
	part := popup_shim_js[i:]
	part = part[:strings.Index(part, "\n})();")+len("\n})();")]
	harness := `
var sent = [], answer = {status: 'default', ask: 'granted'};
function fetch(url, opts) {
  var body = JSON.parse(opts.body);
  sent.push({url: url, body: body});
  var perm = body.action === 'send' ? 'granted' : answer[body.action];
  return Promise.resolve({json: function() { return {ok: true, permission: perm}; }});
}
var window = {};
function check(ok, what) { if (!ok) { console.log('FAIL: ' + what + ' ' + JSON.stringify(sent)); process.exit(1); } }
function run() { eval(` + "`" + `PART` + "`" + `); }
run();
var N = window.Notification;
check(typeof N === 'function', 'no Notification supplied');
setTimeout(function() {
  check(N.permission === 'default' && sent[0].body.action === 'status', 'the status was not read');
  new N('early', {body: 'x'});
  check(sent.length === 1, 'sent before it was allowed');
  var called = '';
  N.requestPermission(function(s) { called = s; }).then(function(s) {
    check(s === 'granted' && N.permission === 'granted', 'the answer was not kept: ' + s);
    setTimeout(function() {
      check(called === 'granted', 'the callback was not answered');
      new N('Agents', {body: 'Waiting for your answer', tag: 'ui-waiting-1'});
      var last = sent[sent.length - 1].body;
      check(last.action === 'send' && last.title === 'Agents' && last.body === 'Waiting for your answer' && last.tag === 'ui-waiting-1', 'the notification was not sent as given');
      // A page with its own keeps it.
      var own = function() {};
      window = {Notification: own};
      run();
      check(window.Notification === own, 'replaced the page\'s own Notification');
      console.log('OK');
    }, 0);
  });
}, 0);
`
	harness = strings.Replace(harness, "PART", strings.ReplaceAll(strings.ReplaceAll(part, `\`, `\\`), "`", "\\`"), 1)
	f := filepath.Join(t.TempDir(), "notify.js")
	if err := os.WriteFile(f, []byte(harness), 0644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, f).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("shim notifications:\n%s", out)
	}
}
