package knowledge

import (
	"net/http"
	"net/http/httptest"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
	"github.com/cmcoffee/snugforge/kvlite"
)

// Knowledge is in the help index: the list as itself, and one collection's
// page as a collection's settings opened from the list, never under the
// collection's own address (core/sitehelp holds a record's page to its rule).
func TestKnowledgeIsInTheHelpIndex(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prevAuth := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(db, "alice", "pw", false)
	signedIn := func(r *http.Request) *http.Request {
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "alice")})
		return r
	}
	T := &KnowledgeApp{}
	T.DB = db
	var got *ui.PageHelp
	prev := ui.OnHelpPageViewed(func(_ *http.Request, p ui.Page) { got = p.Help })
	t.Cleanup(func() { ui.OnHelpPageViewed(prev) })

	T.handleListPage(httptest.NewRecorder(), signedIn(httptest.NewRequest("GET", "/", nil)))
	if got == nil || got.Area != "Knowledge" || got.Link != "" {
		t.Errorf("the list is in the index as Knowledge, at itself: %+v", got)
	}
	got = nil
	T.handleDetailPage(httptest.NewRecorder(), signedIn(httptest.NewRequest("GET", "/c/col-1", nil)))
	if got == nil || got.Area != "Knowledge" || got.Group != "A collection's settings" || got.Link != "/knowledge/" {
		t.Errorf("a collection's page is a collection's settings, opened from the list: %+v", got)
	}
}
