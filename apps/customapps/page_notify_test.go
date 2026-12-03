package customapps

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/gohort/tools/appscript"
)

// app.notify files a notice in the bell of the person using the page, and
// nobody else's: a repeat folds into one with a count, a page check sends
// nothing, and a page is held to pageNotifyPerHour.
func TestThePageNotifiesThePersonUsingIt(t *testing.T) {
	T := sharingTestApp(t)
	spec := AppSpec{Slug: "timer", Name: "Timer", Owner: "alice", RecordKey: "id"}
	call := func(user, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/apps/timer/notify", strings.NewReader(body))
		for _, c := range cookies {
			r.AddCookie(c)
		}
		return appAs(t, T, spec, user, r)
	}

	if w := call("bob", `{"title":"Tea is ready","body":"Four minutes are up."}`); w.Code != 200 {
		t.Fatalf("notify: %d %s", w.Code, w.Body.String())
	}
	got := notices.List(RootDB, "bob")
	if len(got) != 1 || got[0].Title != "Tea is ready" || !strings.Contains(got[0].Body, "Four minutes are up.") || got[0].Link != "/apps/timer/" {
		t.Fatalf("bob's notices: %+v", got)
	}
	if n := len(notices.List(RootDB, "alice")); n != 0 {
		t.Errorf("the owner heard bob's notice: %d", n)
	}
	call("bob", `{"title":"Tea is ready"}`)
	if got := notices.List(RootDB, "bob"); len(got) != 1 || got[0].Count != 2 {
		t.Errorf("a repeat did not fold into one notice: %+v", got)
	}
	if w := call("bob", `{"title":"  "}`); w.Code != http.StatusBadRequest {
		t.Errorf("a notice with no title: %d", w.Code)
	}

	token, end := appscript.BeginCheckScratch("alice", "timer", "id", nil, nil)
	if w := call("bob", `{"title":"From a check"}`, &http.Cookie{Name: appscript.CheckScratchCookie, Value: token}); w.Code != 200 || !strings.Contains(w.Body.String(), `"test":true`) {
		t.Errorf("a page check: %d %s", w.Code, w.Body.String())
	}
	end()
	for _, n := range notices.List(RootDB, "bob") {
		if n.Title == "From a check" {
			t.Error("a page check sent a notice")
		}
	}

	for i := 0; i < pageNotifyPerHour; i++ {
		call("carol", `{"title":"tick"}`)
	}
	if w := call("carol", `{"title":"tick"}`); w.Code != http.StatusTooManyRequests {
		t.Errorf("past the hour's notices: %d", w.Code)
	}
}
