package anvil

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/bgrun"
)

// installWait presses Install (path ends /install) or Install as a new app
// (/install_new) as user and follows the install to its end, answering as
// the install's own reply did before it ran in the background: 200 with
// {ok, message, broken}, or 409 with why it did not go in. A refusal before
// it starts is the POST's own answer.
func installWait(t *testing.T, serve func(user, method, path, body string) *httptest.ResponseRecorder, user, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := serve(user, "POST", path, "{}")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"running"`) {
		return w
	}
	state := strings.TrimSuffix(path, "_new")
	for deadline := time.Now().Add(3 * time.Minute); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var st map[string]any
		json.Unmarshal(serve(user, "GET", state, "").Body.Bytes(), &st)
		if st["progress"] != nil || st["outcome"] == nil {
			continue
		}
		out := httptest.NewRecorder()
		if ok, _ := st["ok"].(bool); ok {
			body := map[string]any{"ok": true, "message": st["outcome"]}
			if b, has := st["broken"]; has {
				body["broken"] = b
			}
			json.NewEncoder(out.Body).Encode(body)
			return out
		}
		out.Code = 409
		json.NewEncoder(out.Body).Encode(map[string]any{"error": strings.TrimPrefix(st["outcome"].(string), "Not installed: ")})
		return out
	}
	t.Fatalf("the install of %s did not end", path)
	return nil
}

// An install runs past the request that started it, one at a time per
// project, says where it is for the whole run (so a page arriving at any
// moment rejoins it), and keeps how it ended for a while. One that panics
// still ends, and says so.
func TestAnInstallRunsInTheBackgroundAndSaysWhereItIs(t *testing.T) {
	l := &installsLive{runs: map[string]*installRun{}}
	reqCtx, endRequest := context.WithCancel(context.Background())
	release := make(chan struct{})
	gotCtx := make(chan context.Context, 1)
	reply, err := l.runInstall(reqCtx, "p1", false, func(ctx context.Context) installResult {
		gotCtx <- ctx
		<-release
		return installResult{ok: true, message: "Installed: Wx now runs your changes."}
	})
	if err != nil || reply.(map[string]any)["running"] != true {
		t.Fatalf("the press did not start it in the background: %v %v", reply, err)
	}
	var ctx context.Context
	select {
	case ctx = <-gotCtx:
	case <-time.After(10 * time.Second):
		t.Fatal("the install never started")
	}
	if st := l.state("p1", time.Now()); !strings.HasPrefix(fmt.Sprint(st["progress"]), "Installing: starting - ") {
		t.Errorf("before its first step: %v", st)
	}
	bgrun.ReportTaskProgress(ctx, "running its checks: 2 of 5")
	if st := l.state("p1", time.Now().Add(41*time.Second)); st["progress"] != "Installing: running its checks: 2 of 5 - 41s" {
		t.Errorf("its steps do not show: %v", st)
	}
	endRequest()
	if ctx.Err() != nil {
		t.Error("leaving the page ended the install")
	}
	if _, err := l.runInstall(context.Background(), "p1", false, func(context.Context) installResult { return installResult{} }); err == nil || !strings.Contains(err.Error(), "already running") {
		t.Errorf("a second install of the same project started: %v", err)
	}
	if _, err := l.runInstall(context.Background(), "p2", false, func(context.Context) installResult { return installResult{ok: true} }); err != nil {
		t.Errorf("another project's install waited on this one: %v", err)
	}
	close(release)
	waitEnded(t, l.runs["p1"])
	st := l.state("p1", time.Now())
	if st["progress"] != nil || st["outcome"] != "Installed: Wx now runs your changes." || st["ok"] != true {
		t.Errorf("how it ended: %v", st)
	}
	if st := l.state("p1", time.Now().Add(keptOutcome+time.Minute)); len(st) != 0 {
		t.Errorf("an old outcome is still shown: %v", st)
	}

	l.runInstall(context.Background(), "p3", false, func(context.Context) installResult { panic("boom") })
	waitEnded(t, l.runs["p3"])
	if st := l.state("p3", time.Now()); st["ok"] != false || !strings.Contains(fmt.Sprint(st["outcome"]), "internal error") {
		t.Errorf("a panicking install: %v", st)
	}
}

// A real install says each step as it goes: what it takes from the app,
// reading its files, checking and saving it, committing. And only the
// project's owner reads how it is going.
func TestAnInstallReportsItsSteps(t *testing.T) {
	T, serve := appProjectWorld(t)
	id := openWx(t, serve)
	var p Project
	UserDB(T.DB, "alice").Get(projectTable, id, &p)
	base, _ := p.baseDir()
	var mu sync.Mutex
	var lines []string
	ctx := bgrun.WithTaskProgress(context.Background(), func(line string) { mu.Lock(); lines = append(lines, line); mu.Unlock() })
	if _, err := installAppCheckout(ctx, UserDB(T.DB, "alice"), "alice", p, base); err != nil {
		t.Fatal(err)
	}
	said := strings.Join(lines, " | ")
	for _, want := range []string{"taking what changed in the app", "reading the app's files", "checking it and saving it", "committing"} {
		if !strings.Contains(said, want) {
			t.Errorf("the install did not say %q: %s", want, said)
		}
	}
	if w := installWait(t, serve, "alice", "/api/project/"+id+"/install"); w.Code != 200 {
		t.Fatalf("install: %d %s", w.Code, w.Body.String())
	}
	if w := serve("alice", "GET", "/api/project/"+id+"/install", ""); !strings.Contains(w.Body.String(), `"outcome"`) {
		t.Errorf("the owner is not told how it went: %s", w.Body.String())
	}
	if w := serve("bob", "GET", "/api/project/"+id+"/install", ""); strings.Contains(w.Body.String(), "outcome") || strings.Contains(w.Body.String(), "Installed") {
		t.Errorf("somebody else read the install: %d %s", w.Code, w.Body.String())
	}
}

// The Install dialog: a page arriving while the project's install runs opens
// it again (as the kind of install it is); one arriving with none running
// opens nothing. Its button posts to the install the dialog is for and
// follows the install's state; an install as a new app that ended reloads
// the page when the dialog closes, so the bar becomes an app's, and a plain
// install does not.
func TestTheInstallDialogRejoinsAndReloadsAfterANewApp(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	script := `var bad = [], opened = [], runs = [], listeners = [], reloads = 0, state = {};
function stub() { return {style: {}, className: '', appendChild: function() {}, set textContent(v) {}}; }
var document = {createElement: stub};
var location = {reload: function() { reloads++; }};
var window = {
  anvilProject: function() { return 'p1'; }, anvilProjectName: function() { return 'Wx'; },
  anvilFetchJSON: function(url) { return Promise.resolve(state[url] || {}); },
  uiSourceHit: function(sources, s) { return (sources || []).indexOf(s) >= 0; },
  addEventListener: function(n, fn) { listeners.push(fn); },
  removeEventListener: function(n, fn) { listeners = listeners.filter(function(f) { return f !== fn; }); },
  uiOpenModal: function(o) { opened.push(o); return {body: stub(), addAction: function() {}}; },
  uiRunButton: function(o) { runs.push(o); return {btn: stub(), status: stub()}; },
};
function anvilAlert(m) { bad.push('alert: ' + m); }
state['api/project/p1/install'] = {progress: 'Installing: running its checks: 2 of 5 - 12s', new_app: true};
` + anvilInstallJS + `
setTimeout(function() {
  if (opened.length !== 1 || opened[0].title !== 'Install as a new app') bad.push('a page arriving mid-install did not reopen it as a new-app install: ' + JSON.stringify(opened.map(function(o) { return o.title; })));
  var r = runs[0] || {};
  if (r.postTo !== 'api/project/p1/install_new' || r.progressURL !== 'api/project/p1/install') bad.push('the new-app button: ' + JSON.stringify(r));
  state['api/project/p1/install'] = {outcome: 'Installed: Wx is one of your apps now.', ok: true, new_app: true};
  listeners.forEach(function(fn) { fn({detail: {sources: ['anvil-install:p1']}}); });
  setTimeout(function() {
    opened[0].onClose();
    if (reloads !== 1) bad.push('an ended new-app install did not reload the page: ' + reloads);
    if (listeners.length) bad.push('the dialog left its listener behind');
    window.anvilInstallDialog(false);
    var r2 = runs[1] || {};
    if (opened[1].title !== 'Install' || r2.postTo !== 'api/project/p1/install') bad.push('the plain install button: ' + JSON.stringify(r2));
    state['api/project/p1/install'] = {outcome: 'Installed.', ok: true, new_app: false};
    listeners.forEach(function(fn) { fn({detail: {sources: ['anvil-install:p1']}}); });
    setTimeout(function() {
      opened[1].onClose();
      if (reloads !== 1) bad.push('a plain install reloaded the page');
      bad.forEach(function(b) { console.log(b); });
    }, 20);
  }, 20);
}, 400);
`
	f := filepath.Join(t.TempDir(), "install.js")
	os.WriteFile(f, []byte(script), 0o600)
	out, err := exec.Command(node, f).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("%v\n%s", err, out)
	}
	// Nothing running: arriving opens nothing.
	idle := strings.Replace(script, `state['api/project/p1/install'] = {progress: 'Installing: running its checks: 2 of 5 - 12s', new_app: true};`, `state['api/project/p1/install'] = {outcome: 'Installed.', ok: true};`, 1)
	idle = strings.Replace(idle, "setTimeout(function() {\n  if (opened.length", "setTimeout(function() {\n  console.log(opened.length ? 'opened with nothing running' : ''); return;\n  if (opened.length", 1)
	os.WriteFile(f, []byte(idle), 0o600)
	if out, err := exec.Command(node, f).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "" {
		t.Errorf("idle arrival: %v\n%s", err, out)
	}
}

// waitEnded waits for r to end, or fails the test.
func waitEnded(t *testing.T, r *installRun) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(10 * time.Second):
		t.Fatal("the install never ended")
	}
}
