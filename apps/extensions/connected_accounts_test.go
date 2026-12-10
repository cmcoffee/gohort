package extensions

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// Someone not given Connected accounts finds them off the Extensions page;
// /account/api/connections refuses them as well.
func TestConnectedAccountsNotGivenAreOffTheExtensionsPage(t *testing.T) {
	app, req := authedExtensions(t)
	serve(app)
	page := func() string {
		w := httptest.NewRecorder()
		app.servePage(w, req(http.MethodGet, "/"))
		return w.Body.String()
	}
	if !strings.Contains(page(), `"title":"Connected accounts"`) {
		t.Fatal("no Connected accounts before the feature is narrowed")
	}
	SetFeatureAllowedUsers(RootDB, PersonalFeature.ConnectedAccounts.Key, []string{"someone-else"})
	t.Cleanup(func() { SetFeatureAllowedUsers(RootDB, PersonalFeature.ConnectedAccounts.Key, []string{FeatureEveryone}) })
	if p := page(); strings.Contains(p, `"title":"Connected accounts"`) || !strings.Contains(p, `"title":"Tools"`) {
		t.Error("Connected accounts is still on the page, or the page lost more than it")
	}
}
