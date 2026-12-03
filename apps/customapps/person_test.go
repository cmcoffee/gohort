package customapps

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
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
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &got) != nil || got != p {
		t.Errorf("app.me(): %d %s, want %+v", w.Code, w.Body.String(), p)
	}
	for _, s := range []string{"a@b", "a b@c.d", "@c.d", "a@"} {
		if looksLikeEmail(s) {
			t.Errorf("%q read as an email address", s)
		}
	}
}
