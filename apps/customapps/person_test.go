package customapps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/netgate"
	"github.com/cmcoffee/gohort/tools/appscript"
	"github.com/cmcoffee/snugforge/kvlite"
)

// An app is told who is using it, as an agent is: the page through app.me()
// and its scripts through caller_username, caller_name and caller_email
// beside caller and caller_role, set last so a param cannot name someone
// else. caller keeps the alias an app's records may already be keyed by.
func TestAnAppIsToldWhoIsUsingIt(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:sam@example.com", AuthUser{Username: "sam@example.com", DisplayName: "Sam Rivera"})
	adb.Set(AuthTable, "user:robin", AuthUser{Username: "robin"})
	prevAuth := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prevAuth })

	T := sharingTestApp(t)
	spec := AppSpec{Slug: "kite", Name: "Kite", Owner: "sam@example.com", RecordKey: "id"}
	p := personFor(spec, "sam@example.com")
	if p.Username != "sam@example.com" || p.Name != "Sam Rivera" || p.Email != "sam@example.com" || p.Role != "owner" || !appscript.IsCallerAlias(p.ID) {
		t.Errorf("the owner: %+v", p)
	}
	if r := personFor(spec, "robin"); r.Name != "robin" || r.Email != "" || r.Username != "robin" {
		t.Errorf("a person with no display name and a username that is not an email: %+v", r)
	}

	args := map[string]any{"caller_name": "someone else", "caller_email": "forged@example.com"}
	withPerson(args, spec, "sam@example.com")
	if args["caller_name"] != "Sam Rivera" || args["caller_email"] != "sam@example.com" || args["caller_username"] != "sam@example.com" || args["caller"] != p.ID {
		t.Errorf("a script's caller values: %+v", args)
	}

	w := appAs(t, T, spec, "sam@example.com", httptest.NewRequest(http.MethodGet, "/apps/kite/me", nil))
	var got appPerson
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got, p) {
		t.Errorf("app.me(): %d %s, want %+v", w.Code, w.Body.String(), p)
	}
	for _, s := range []string{"a@b", "a b@c.d", "@c.d", "a@"} {
		if looksLikeEmail(s) {
			t.Errorf("%q read as an email address", s)
		}
	}
}

// A test load (an assistant's one-off load of a working copy, or a page
// check) is told of a stand-in person, so the page shows a name and an email
// without the owner's own reaching the assistant, and a route it may not
// really use answers with a stand-in rather than a refusal that reads as the
// app being broken. The owner's own preview still shows them.
func TestATestLoadIsToldOfAStandInPerson(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:sam@example.com", AuthUser{Username: "sam@example.com", DisplayName: "Sam Rivera"})
	prevAuth := AuthDB
	AuthDB = func() Database { return adb }
	t.Cleanup(func() { AuthDB = prevAuth })
	prevAssets := AppAssetsDir()
	SetAppAssetsDir(t.TempDir())
	t.Cleanup(func() { SetAppAssetsDir(prevAssets) })
	T := sharingTestApp(t)
	prevHost := hostApp
	hostApp = T
	t.Cleanup(func() { hostApp = prevHost })
	spec := AppSpec{Slug: "kite", Name: "Kite", Owner: "sam@example.com", RecordKey: "id"}
	SaveAppSpec(spec)

	as := func(cookie PageCheckCookie, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
		return appAs(t, T, spec, "sam@example.com", r)
	}
	load, end, err := CheckPreview("sam@example.com", spec, true)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	var me appPerson
	json.Unmarshal(as(load, http.MethodGet, "/apps/kite/me", "").Body.Bytes(), &me)
	if me.Name != standInName || me.Email != standInEmail || me.Role != "owner" || me.ID != personFor(spec, "sam@example.com").ID {
		t.Errorf("a test load's person: %+v", me)
	}
	if w := as(load, http.MethodPost, "/apps/kite/ask", `{"prompt":"hi"}`); w.Code != 200 || !strings.Contains(w.Body.String(), "stand-in") {
		t.Errorf("ask on a test load: %d %s", w.Code, w.Body.String())
	}
	if w := as(load, http.MethodPost, "/apps/kite/ask", `{"prompt":"hi","json":true}`); !strings.Contains(w.Body.String(), `"text":"{}"`) {
		t.Errorf("a JSON ask on a test load: %s", w.Body.String())
	}
	if w := as(load, http.MethodGet, "/apps/kite/work", ""); w.Code != 200 || !strings.Contains(w.Body.String(), `"items":[]`) {
		t.Errorf("work on a test load: %d %s", w.Code, w.Body.String())
	}

	tok, err := startAppPreview("sam@example.com", spec, false, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { endPreviewToken(tok) })
	own := PageCheckCookie{Name: previewCookie, Value: tok}
	json.Unmarshal(as(own, http.MethodGet, "/apps/kite/me", "").Body.Bytes(), &me)
	if me.Name != "Sam Rivera" || me.Email != "sam@example.com" {
		t.Errorf("the owner's own preview: %+v", me)
	}
	if w := as(own, http.MethodPost, "/apps/kite/ask", `{"prompt":"hi"}`); strings.Contains(w.Body.String(), "stand-in") {
		t.Errorf("the owner's own preview was given a stand-in answer: %s", w.Body.String())
	}

	args := map[string]any{}
	withPerson(args, spec, "sam@example.com", withTestLoad(httptest.NewRequest(http.MethodGet, "/", nil)))
	if args["caller_name"] != standInName || args["caller_email"] != standInEmail {
		t.Errorf("a script run on a test load: %+v", args)
	}
}

// app.me() and a script's me() say the person's groups among those the app
// is shared with (never their others), and whether they administer gohort:
// so each team can have its own part of an app, and an administrator can be
// shown what only they should see.
func TestAnAppIsToldThePersonsGroupsAndWhetherTheyAdminister(t *testing.T) {
	T, team, everyone := groupShareFixture(t)
	auth := AuthDB()
	AuthSetUser(auth, "dana", "pw", true)
	other, _ := SaveAppGroup(auth, AppGroup{Name: "Other", Apps: []string{"/apps"}, Shareable: true})
	t.Cleanup(func() { DeleteAppGroup(auth, other.ID) })
	AuthSetUserGroups(auth, "alice", []string{team.ID, everyone.ID, other.ID})
	AuthSetUserGroups(auth, "dana", []string{team.ID})
	spec := SaveAppSpec(AppSpec{Slug: "tally", Name: "Tally", Owner: "alice", SharedGroups: []string{team.ID}})

	if p := personFor(spec, "bob"); len(p.Groups) != 1 || p.Groups[0].ID != team.ID || p.Groups[0].Name != "Team" || p.Admin {
		t.Errorf("bob, in the team the app is shared with: %+v", p)
	}
	if p := personFor(spec, "alice"); len(p.Groups) != 1 || p.Groups[0].Name != "Team" {
		t.Errorf("the owner's groups the app is not shared with were told: %+v", p.Groups)
	}
	if p := personFor(spec, "carol"); p.Groups == nil || len(p.Groups) != 0 {
		t.Errorf("someone in no group: %+v", p.Groups)
	}
	// An administrator is told as one only on a request that proved it:
	// with no request (a schedule, an agent's action), or from an address
	// off admin_allowed_ips, they are not (0.9.1345).
	if p := personFor(spec, "dana"); p.Admin {
		t.Errorf("an administrator with no request behind the run was told as one: %+v", p)
	}
	if w := appAs(t, T, spec, "dana", httptest.NewRequest(http.MethodGet, "/apps/tally/me", nil)); !strings.Contains(w.Body.String(), `"admin":true`) {
		t.Errorf("an administrator's own request was not told as one: %d %s", w.Code, w.Body.String())
	}
	prevIPs := netgate.LoadAdminAllowedIPsFunc
	netgate.LoadAdminAllowedIPsFunc = func() string { return "10.0.0.0/8" }
	t.Cleanup(func() { netgate.LoadAdminAllowedIPsFunc = prevIPs })
	off := httptest.NewRequest(http.MethodGet, "/apps/tally/me", nil)
	off.RemoteAddr = "192.168.1.5:4000"
	if w := appAs(t, T, spec, "dana", off); !strings.Contains(w.Body.String(), `"admin":false`) {
		t.Errorf("an administrator from an unlisted address was told as one: %d %s", w.Code, w.Body.String())
	}
	netgate.LoadAdminAllowedIPsFunc = prevIPs

	args := map[string]any{"caller_groups": `[{"id":"forged"}]`, "caller_admin": "true"}
	withPerson(args, spec, "bob")
	if args["caller_admin"] != "false" || !strings.Contains(args["caller_groups"].(string), `"name":"Team"`) || strings.Contains(args["caller_groups"].(string), "forged") {
		t.Errorf("a script's caller values: %+v", args)
	}
	w := appAs(t, T, spec, "bob", httptest.NewRequest(http.MethodGet, "/apps/tally/me", nil))
	if !strings.Contains(w.Body.String(), `"groups":[{"id":"`+team.ID+`","name":"Team"}]`) || !strings.Contains(w.Body.String(), `"admin":false`) {
		t.Errorf("app.me(): %d %s", w.Code, w.Body.String())
	}
}
