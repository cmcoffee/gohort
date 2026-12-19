package admin

// The administrator's "ask before writes through any API": set from the
// Oversight page, read by every key, logged as a setting, and an
// administrator's alone to change.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestTheAdministratorSetsAskBeforeWritesForEveryKey(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevRoot, prevAuth := RootDB, AuthDB
	RootDB = db
	AuthDB = func() Database { return db }
	t.Cleanup(func() { RootDB, AuthDB = prevRoot, prevAuth })
	AuthSetUser(db, "root", "pw", true)
	AuthSetUser(db, "alice", "pw", false)
	a := &AdminApp{db: db}
	mux := http.NewServeMux()
	a.registerAPIWritesRoutes(mux)
	do := func(user, method, body string) (int, string) {
		t.Helper()
		r := httptest.NewRequest(method, "/"+apiWritesSource, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, user)})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	ask := func() bool {
		t.Helper()
		code, body := do("root", "GET", "")
		var got apiWritesSetting
		if code != 200 || json.Unmarshal([]byte(body), &got) != nil {
			t.Fatalf("GET: %d %s", code, body)
		}
		return got.Ask
	}
	if ask() || Secure().DeploymentAsksBeforeWrites() {
		t.Fatal("on by default; it is off until an administrator turns it on")
	}
	if code, _ := do("alice", "POST", `{"ask":true}`); code < 400 || Secure().DeploymentAsksBeforeWrites() {
		t.Fatalf("somebody who is not an administrator turned it on: %d", code)
	}
	if code, body := do("root", "POST", `{"ask":true}`); code >= 400 {
		t.Fatalf("POST: %d %s", code, body)
	}
	if !ask() || !Secure().DeploymentAsksBeforeWrites() || !(SecureCredential{}).AsksBefore("POST") {
		t.Fatal("turned on, a key set to Never does not ask before a write")
	}
	if code, body := do("root", "POST", `{"ask":false}`); code >= 400 {
		t.Fatalf("POST: %d %s", code, body)
	}
	if ask() || Secure().DeploymentAsksBeforeWrites() {
		t.Fatal("turned off, it stayed on")
	}
	logged := map[string]bool{}
	for _, e := range activity.List(db, activity.Filter{Kind: activity.Settings}) {
		logged[e.Detail] = true
	}
	for _, want := range []string{"set ask_before_api_writes=on", "set ask_before_api_writes=off"} {
		if !logged[want] {
			t.Errorf("not in the activity log: %q (%v)", want, logged)
		}
	}
}

// It sits on the Oversight page, beside the sites agents may send to.
func TestAskBeforeWritesIsOnTheOversightPage(t *testing.T) {
	b, err := json.Marshal((&AdminApp{}).governanceSections())
	if err != nil {
		t.Fatal(err)
	}
	page := string(b)
	at, sites := strings.Index(page, `"source":"`+apiWritesSource+`"`), strings.Index(page, `"source":"`+outboundSitesSource+`"`)
	if at < 0 || sites < 0 || at > sites {
		t.Errorf("the switch is not on the page just above the sites (%d, %d)", at, sites)
	}
}
