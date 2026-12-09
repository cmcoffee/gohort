package appscript

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An action's script tells the person it ran for something: the notice lands
// in their notifications, the same title again folds into it, and only the
// first is forwarded. A data source may not notify.
func TestAnActionNotifiesThePersonItRanFor(t *testing.T) {
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Skip("no cache directory for folders outside /tmp")
	}
	root, err := os.MkdirTemp(cache, "gohort-notify-test-")
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	prevWS := WorkspacesDir()
	SetWorkspacesDir(filepath.Join(root, "ws"))
	t.Cleanup(func() { SetWorkspacesDir(prevWS) })
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	var mu sync.Mutex
	var forwarded []string
	prevFwd := NoticeForwarder
	NoticeForwarder = func(user, source, title, body string) {
		mu.Lock()
		forwarded = append(forwarded, user+"|"+title)
		mu.Unlock()
	}
	t.Cleanup(func() { NoticeForwarder = prevFwd })

	script := `
import json
from gohort import notify
a = notify("3 new cases", "CASE-1, CASE-2, CASE-3")
b = notify("3 new cases", "again")
print(json.dumps({"message": "ok", "result": {"a": a, "b": b}}))
`
	out, err := Job{Owner: "alice", Slug: "prep", Kind: "action", Name: "check", Script: script, Args: map[string]any{}, Caller: "bob"}.Run()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	if strings.Contains(out, "sandbox") && strings.Contains(out, "not") && !strings.Contains(out, "sent") {
		t.Skipf("no sandbox here: %s", out)
	}
	if !strings.Contains(out, `"a": "sent"`) || !strings.Contains(out, "noted again (2 times") {
		t.Errorf("script saw: %s", out)
	}
	got := notices.List(RootDB, "bob")
	if len(got) != 1 || got[0].Title != "3 new cases" || got[0].Count != 2 || !strings.Contains(got[0].Body, "/apps/prep/") {
		t.Errorf("bob's notices: %+v", got)
	}
	if len(notices.List(RootDB, "alice")) != 0 {
		t.Error("the owner was notified of a run somebody else made")
	}
	for i := 0; i < 50; i++ { // forwarding is async
		mu.Lock()
		n := len(forwarded)
		mu.Unlock()
		if n > 0 {
			break
		}
		sleepBriefly()
	}
	mu.Lock()
	if len(forwarded) != 1 || forwarded[0] != "bob|3 new cases" {
		t.Errorf("forwarded: %v", forwarded)
	}
	mu.Unlock()

	// A data source may not.
	out, _ = Job{Owner: "alice", Slug: "prep", Kind: "data", Name: "list", Script: `
import json
try:
    from gohort import notify
    notify("hi")
    r = "sent"
except Exception as e:
    r = str(e)
print(json.dumps({"r": r}))
`, Args: map[string]any{}, Caller: "bob"}.Run()
	if strings.Contains(out, `"r": "sent"`) {
		t.Errorf("a data source notified: %s", out)
	}
}

func sleepBriefly() { time.Sleep(20 * time.Millisecond) }

// A run for someone other than the app's owner reaches credentials as them,
// with the app's lend; a write that waits for their own account tells the
// owner once per person and credential and tells the host. The owner's own
// run, and a run for nobody in particular, are left as they were.
func TestARunForSomeoneElseReachesCredentialsAsThem(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	var heard []string
	j := Job{CredentialLend: func(string) string { return "write" }, OnConnectNeeded: func(owner, name string) { heard = append(heard, owner+"/"+name) },
		DeploymentLend: func(string) string { return "read" }}

	for _, caller := range []string{"", "alice"} {
		sess := &ToolSession{Username: "alice"}
		j.credentialsFor(sess, "alice", caller, "notes")
		if sess.CredentialPerson != "" || sess.CredentialConnectPrompt != nil {
			t.Errorf("caller %q: the owner's run reaches credentials as someone else", caller)
		}
		// The deployment's lend to a deployment app is every run's, the
		// owner's own included.
		if sess.DeploymentLend == nil || sess.DeploymentLend("news") != "read" {
			t.Errorf("caller %q: the run does not carry the deployment's lend", caller)
		}
	}
	sess := &ToolSession{Username: "alice"}
	j.credentialsFor(sess, "alice", "bob", "notes")
	if sess.DeploymentLend == nil {
		t.Error("bob's run does not carry the deployment's lend")
	}
	if sess.CredentialPerson != "bob" || sess.CredentialLend == nil || sess.CredentialLend("wiki") != "write" {
		t.Fatalf("bob's run: person %q, lend set %v", sess.CredentialPerson, sess.CredentialLend != nil)
	}
	sess.CredentialConnectPrompt("alice", "wiki")
	sess.CredentialConnectPrompt("alice", "wiki")
	if len(heard) != 2 || heard[0] != "alice/wiki" {
		t.Errorf("the host heard %v", heard)
	}
	ns := notices.List(RootDB, "alice")
	if len(ns) != 1 || ns[0].Count != 2 || !strings.Contains(ns[0].Title, "bob needs their own wiki account") || !strings.Contains(ns[0].Body, "What it reaches") {
		t.Errorf("the owner's notice: %+v", ns)
	}
	if len(ns) == 1 && ns[0].Link != "/apps/notes/_settings" {
		t.Errorf("the owner's notice does not open the app's settings: %q", ns[0].Link)
	}
}

// A notice an app's script sends opens the app.
func TestAnAppsOwnNoticeOpensTheApp(t *testing.T) {
	prevRoot := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prevRoot })
	if _, err := notifier("bob", "alice", "notes", nil)("3 new cases", "see them"); err != nil {
		t.Fatal(err)
	}
	if ns := notices.List(RootDB, "bob"); len(ns) != 1 || ns[0].Link != "/apps/notes/" {
		t.Errorf("the notice: %+v", ns)
	}
}
