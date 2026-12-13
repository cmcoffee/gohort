package account

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// A personal feature someone is not given is gone from the Account page and
// refused at its endpoints, for them and no one else.
func TestAFeatureNotGivenIsOffTheAccountPage(t *testing.T) {
	T, sess := accountFixture(t)
	for _, k := range []string{PersonalFeature.APIKeys.Key, PersonalFeature.ConnectedAccounts.Key, PersonalFeature.YourData.Key} {
		SetFeatureAllowedUsers(RootDB, k, []string{"bob"})
		t.Cleanup(func() { SetFeatureAllowedUsers(RootDB, k, []string{FeatureEveryone}) })
	}
	page := func(who string) string {
		w := httptest.NewRecorder()
		T.servePage(w, as(httptest.NewRequest("GET", "/", nil), sess[who]))
		return w.Body.String()
	}
	alice, bob := page("alice"), page("bob")
	for _, gone := range []string{"API keys (personal access)", "MCP endpoint", "Export everything", "api/spending/keys"} {
		if strings.Contains(alice, gone) {
			t.Errorf("alice's page still has %q", gone)
		}
		if !strings.Contains(bob, gone) {
			t.Errorf("bob, who has the features, lost %q", gone)
		}
	}

	serve := routed(T)
	for _, rt := range []struct{ method, path, body string }{
		{"GET", "/api/tokens", ""},
		{"POST", "/api/tokens", `{"name":"laptop"}`},
		{"GET", "/api/token-targets", ""},
		{"GET", "/api/spending/keys", ""},
		{"GET", "/api/connections", ""},
		{"GET", "/oauth/start?cred=x", ""},
		{"GET", "/mcp/connect?server=x", ""},
		{"GET", "/api/artifacts/export?all=1", ""},
		{"POST", "/api/artifacts/import", `{"bundle":"gohort.bundle/v1","artifacts":[]}`},
	} {
		do := func(who string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			serve(w, as(httptest.NewRequest(rt.method, "/account"+rt.path, strings.NewReader(rt.body)), sess[who]))
			return w
		}
		if w := do("alice"); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "is not turned on for your account") {
			t.Errorf("%s %s for alice: %d %s", rt.method, rt.path, w.Code, w.Body.String())
		}
		if w := do("bob"); w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "is not turned on") {
			t.Errorf("%s %s refused bob, who has the feature", rt.method, rt.path)
		}
	}
	if len(ListAccountTokens("alice")) != 0 {
		t.Error("a key was made for alice")
	}
}
