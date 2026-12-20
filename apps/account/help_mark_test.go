package account

import (
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Account is in the help index, at its own address, so "where do I" questions
// about it are answered from the page (core/sitehelp).
func TestAccountIsInTheHelpIndex(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(db, "alice", "pw", false)
	var got *ui.PageHelp
	prev := ui.OnHelpPageViewed(func(_ *http.Request, p ui.Page) { got = p.Help })
	t.Cleanup(func() { ui.OnHelpPageViewed(prev) })
	T := &Account{}
	T.DB = db
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "alice")})
	T.servePage(httptest.NewRecorder(), r)
	if got == nil || got.Area != "Account" || got.Link != "" || got.Group != "" {
		t.Errorf("Account should be in the index as itself: %+v", got)
	}
}
