package extensions

import (
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Extensions is in the help index, at its own address, so "where do I" questions
// about it are answered from the page (core/sitehelp).
func TestExtensionsIsInTheHelpIndex(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(db, "alice", "pw", false)
	var got *ui.PageHelp
	prev := ui.OnHelpPageViewed(func(_ *http.Request, p ui.Page) { got = p.Help })
	t.Cleanup(func() { ui.OnHelpPageViewed(prev) })
	T := &Extensions{}
	T.DB = db
	r := httptest.NewRequest("GET", "/", nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "alice")})
	T.servePage(httptest.NewRecorder(), r)
	if got == nil || got.Area != "Extensions" || got.Link != "" || got.Group != "" {
		t.Errorf("Extensions should be in the index as itself: %+v", got)
	}
}
