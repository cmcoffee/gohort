package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/desktopsignin"
)

// TestAPIKeyUserAcceptsBothEnvelopes: gohort's own clients send X-API-Key, but
// most third-party integrations send "Authorization: Bearer" and some can send
// nothing else — an OpenAI-compatible client library, a voice platform's
// custom-LLM config. Same token, different envelope; both must resolve.
func TestAPIKeyUserAcceptsBothEnvelopes(t *testing.T) {
	const good = "tok-good"
	prev := apiKeyValidators
	apiKeyValidators = nil
	RegisterAPIKeyValidator(func(k string) (string, bool) {
		if k == good {
			return "alice", true
		}
		return "", false
	})
	t.Cleanup(func() { apiKeyValidators = prev })

	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{"x-api-key", map[string]string{"X-API-Key": good}, "alice"},
		{"bearer", map[string]string{"Authorization": "Bearer " + good}, "alice"},
		{"bearer lowercase scheme", map[string]string{"Authorization": "bearer " + good}, "alice"},
		{"bearer with padding", map[string]string{"Authorization": "Bearer   " + good + "  "}, "alice"},
		// X-API-Key wins when both are present — gohort's own clients keep
		// their path even behind a proxy that adds an Authorization header.
		{"both", map[string]string{"X-API-Key": good, "Authorization": "Bearer nope"}, "alice"},
		{"unknown token", map[string]string{"Authorization": "Bearer nope"}, ""},
		{"no credential", nil, ""},
		// A non-Bearer scheme is not a token — Basic auth must not be read as one.
		{"basic auth ignored", map[string]string{"Authorization": "Basic " + good}, ""},
		{"empty bearer", map[string]string{"Authorization": "Bearer "}, ""},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		for k, v := range c.headers {
			r.Header.Set(k, v)
		}
		if got := APIKeyUser(r); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

// The desktop bridge publishes its tools straight into the LLM catalog, so the
// names it mints have to survive the same check llm.go applies to every catalog
// it builds. They did not: the prefix was "from_client." and a dot is outside
// the accepted class, so dropInvalidlyNamedTools removed the ENTIRE desktop
// surface from every request — silently, since dropping is per-tool and the
// rest of the catalog still worked.
func TestClientToolNamesSurviveTheLLMNameGuard(t *testing.T) {
	// Left: what a desktop announces. Right: what the model must see.
	for raw, want := range map[string]string{
		"contacts_lookup":            "from_client_contacts_lookup",
		"filesystem_read_local_file": "from_client_filesystem_read_local_file",
		// Legacy dotted announces (a desktop that hasn't been rebuilt) have to
		// keep working — the server sanitizes, it doesn't require an upgrade.
		"contacts.lookup":            "from_client_contacts_lookup",
		"filesystem.read_local_file": "from_client_filesystem_read_local_file",
	} {
		got := ClientToolName(raw)
		if got != want {
			t.Errorf("ClientToolName(%q) = %q, want %q", raw, got, want)
		}
		if !validLLMToolName(got) {
			t.Errorf("ClientToolName(%q) = %q, which the model APIs reject", raw, got)
		}
	}
}

// A name that sanitizes to nothing can't be addressed by the model, so it must
// not be offered at all rather than published as a bare prefix.
func TestClientToolNameRejectsUnusableInput(t *testing.T) {
	for _, raw := range []string{"", "   ", "...", "///"} {
		if got := ClientToolName(raw); got != "" {
			t.Errorf("ClientToolName(%q) = %q, want \"\"", raw, got)
		}
	}
}

// Agent allow-lists persisted under the dotted spelling are still on disk. The
// gates that ask "is this a client-bridge tool?" have to recognize both, or a
// saved entry stops resolving and self-heal strips it.
func TestIsClientToolNameAcceptsBothSpellings(t *testing.T) {
	for _, name := range []string{
		"from_client_contacts_lookup",
		"from_client.contacts.lookup",
	} {
		if !IsClientToolName(name) {
			t.Errorf("IsClientToolName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "fetch_url", "from_clientele_tool"} {
		if IsClientToolName(name) {
			t.Errorf("IsClientToolName(%q) = true, want false", name)
		}
	}
}

// A desktop that upgrades announces "contacts_lookup" while the persisted set
// still holds "contacts.lookup" from its last run. Both sanitize to one exposed
// name, and the catalog must carry it ONCE — a duplicate name in the tool list
// is its own provider error.
func TestLocalToolsForUserDedupsAcrossTheRename(t *testing.T) {
	const user = "dedup-test-user"
	live := &desktopClient{user: user, tools: []DesktopToolDescriptor{
		{Name: "contacts_lookup", Desc: "new spelling"},
	}}
	stale := &desktopClient{user: user, tools: []DesktopToolDescriptor{
		{Name: "contacts.lookup", Desc: "old spelling"},
	}}
	desktopReg.add(stale)
	desktopReg.add(live) // newest-connected wins
	defer func() { desktopReg.remove(live); desktopReg.remove(stale) }()

	tools := LocalToolsForUser(user)
	if len(tools) != 1 {
		names := make([]string, 0, len(tools))
		for _, tl := range tools {
			names = append(names, tl.Name())
		}
		t.Fatalf("got %d tools %v, want 1", len(tools), names)
	}
	if got := tools[0].Name(); got != "from_client_contacts_lookup" {
		t.Errorf("exposed name = %q, want from_client_contacts_lookup", got)
	}
}

// Someone who may open exactly one app goes straight to it in place of the
// dashboard. Not someone with more, and never an administrator.
func TestSomeoneWithOneAppGoesStraightToIt(t *testing.T) {
	acctFixture(t)
	prevAuth := AuthDB
	AuthDB = func() Database { return RootDB }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(RootDB, "erin", "pw", false)
	AuthSetUser(RootDB, "dana", "pw", false)
	AuthSetUser(RootDB, "root", "pw", true)
	AuthSetUserApps(RootDB, "erin", []string{"/notes"})
	AuthSetUserApps(RootDB, "dana", []string{"/notes", "/apps"})
	host := dashboardHost{apps: []dashApp{
		{name: "Notes", desc: "notes", path: "/notes", app: pinApp{}},
		{name: "My Apps", desc: "apps", path: "/apps", app: pinApp{}},
	}}
	page := func(h dashboardHost, user string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.handleRoot(w, asUser(t, "/", user))
		return w
	}
	if w := page(host, "erin"); w.Code != http.StatusFound || w.Header().Get("Location") != "/notes" {
		t.Errorf("one app: %d %q", w.Code, w.Header().Get("Location"))
	}
	if w := page(host, "dana"); w.Code != http.StatusOK {
		t.Errorf("two apps: %d", w.Code)
	}
	one := dashboardHost{apps: host.apps[:1]}
	if w := page(one, "root"); w.Code != http.StatusOK {
		t.Errorf("an administrator with one app was sent to it: %d", w.Code)
	}
}

// The personal features hold wherever someone reaches gohort from: a person
// not given API keys has their keys refused, and kept for when they are given
// them back; one not given Desktop tools lends none. The administrators keep
// both whatever the list says, and neither is ever offered as a key's scope.
func TestThePersonalFeaturesHold(t *testing.T) {
	acctFixture(t)
	prevAuth := AuthDB
	AuthDB = func() Database { return RootDB }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(RootDB, "erin", "pw", false)
	AuthSetUser(RootDB, "root", "pw", true)

	erinKey := MintAccountToken("erin", "laptop")
	rootKey := MintAccountToken("root", "laptop")
	persistDesktopKnownTools("erin", []DesktopToolDescriptor{{Name: "contacts_search"}})
	if _, ok := lookupAccountTokenOwner(erinKey.Token); !ok || len(LocalToolsForUser("erin")) != 1 {
		t.Fatal("before any list is set, the personal features are not everyone's")
	}

	SetFeatureAllowedUsers(RootDB, PersonalFeature.APIKeys.Key, []string{"someone-else"})
	SetFeatureAllowedUsers(RootDB, PersonalFeature.DesktopTools.Key, nil)
	if _, ok := lookupAccountTokenOwner(erinKey.Token); ok {
		t.Error("a key still works without API keys")
	}
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("X-API-Key", erinKey.Token)
	if AccountTokenFromRequest(r) != nil {
		t.Error("the key still reads off a request")
	}
	if len(ListAccountTokens("erin")) != 1 {
		t.Error("the keys were deleted, not kept")
	}
	if n := len(LocalToolsForUser("erin")); n != 0 {
		t.Errorf("lends %d desktop tools without Desktop tools", n)
	}
	if _, ok := lookupAccountTokenOwner(rootKey.Token); !ok || !PersonalFeature.DesktopTools.AllowedFor("root") {
		t.Error("an administrator lost a personal feature")
	}

	SetFeatureAllowedUsers(RootDB, PersonalFeature.APIKeys.Key, []string{"erin"})
	if u, ok := lookupAccountTokenOwner(erinKey.Token); !ok || u != "erin" {
		t.Error("the key did not come back with the feature")
	}
	for _, k := range []string{PersonalFeature.APIKeys.Key, PersonalFeature.ConnectedAccounts.Key, PersonalFeature.YourData.Key, PersonalFeature.DesktopTools.Key} {
		if !registeredFeature(k).Personal {
			t.Errorf("%s is not registered as personal, so a key's scope would offer it", k)
		}
	}
	if registeredFeature(desktopBridgeFeatureKey).Personal {
		t.Error("a door a key opens is marked personal")
	}
}

// Signing the desktop app in from the person's browser: the app starts with
// the hash of its secret; the page, signed out, keeps the code and sends them
// to sign in, and the dashboard brings them back; signed in, it shows the
// code to compare and confirms only from this site; the app's claim waits
// until then and returns a session for them, once.
func TestTheDesktopAppSignsInFromTheBrowser(t *testing.T) {
	acctFixture(t)
	prevAuth := AuthDB
	AuthDB = func() Database { return RootDB }
	t.Cleanup(func() { AuthDB = prevAuth })
	AuthSetUser(RootDB, "dana", "pw", false)

	post := func(h http.HandlerFunc, target, body string, r *http.Request) *httptest.ResponseRecorder {
		if r == nil {
			r = httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
		}
		w := httptest.NewRecorder()
		h(w, r)
		return w
	}
	w := post(handleDesktopSigninStart, "/api/desktop/signin/start", `{"challenge":"`+desktopsignin.Challenge("app-secret")+`"}`, nil)
	var started struct{ Code, Phrase, URL string }
	json.Unmarshal(w.Body.Bytes(), &started)
	if w.Code != http.StatusOK || started.Code == "" || !strings.HasPrefix(started.URL, "/desktop/signin?code=") {
		t.Fatalf("start: %d %s", w.Code, w.Body.String())
	}
	claim := func(verifier string) *httptest.ResponseRecorder {
		return post(handleDesktopSigninClaim, "/api/desktop/signin/claim", `{"code":"`+started.Code+`","verifier":"`+verifier+`"}`, nil)
	}
	if w := claim("app-secret"); w.Code != http.StatusAccepted {
		t.Errorf("before confirming the claim got %d, want 202", w.Code)
	}

	// Signed out: off to sign in, the code kept for the way back.
	w = httptest.NewRecorder()
	handleDesktopSigninPage(w, httptest.NewRequest(http.MethodGet, started.URL, nil))
	if w.Code != http.StatusFound || w.Header().Get("Location") != "/login" || !strings.Contains(w.Header().Get("Set-Cookie"), desktopSigninCookie+"="+started.Code) {
		t.Fatalf("signed out: %d %v", w.Code, w.Header())
	}
	r := asUser(t, "/", "dana")
	r.AddCookie(&http.Cookie{Name: desktopSigninCookie, Value: started.Code})
	w = httptest.NewRecorder()
	(&dashboardHost{}).handleRoot(w, r)
	if w.Code != http.StatusFound || w.Header().Get("Location") != started.URL {
		t.Errorf("after signing in the dashboard did not send them back: %d %s", w.Code, w.Header().Get("Location"))
	}

	w = httptest.NewRecorder()
	handleDesktopSigninPage(w, asUser(t, started.URL, "dana"))
	if b := w.Body.String(); !strings.Contains(b, started.Phrase) || !strings.Contains(b, "as dana") {
		t.Errorf("the page does not show the code to compare, for dana")
	}

	confirm := func(r *http.Request) int {
		r.Method = http.MethodPost
		w := httptest.NewRecorder()
		handleDesktopSigninConfirm(w, r)
		return w.Code
	}
	cross := asUser(t, "/desktop/signin/confirm?code="+started.Code, "dana")
	cross.Header.Set("Sec-Fetch-Site", "cross-site")
	if got := confirm(cross); got != http.StatusForbidden {
		t.Errorf("a page elsewhere confirmed: %d", got)
	}
	// Same site but another origin: the browser sends the Lax cookie and
	// says "same-site", so only the origin itself tells them apart.
	for _, origin := range []string{"http://example.com:9999", "http://other.example.com", "http://127.0.0.1:5173"} {
		r := asUser(t, "/desktop/signin/confirm?code="+started.Code, "dana")
		r.Header.Set("Origin", origin)
		r.Header.Set("Sec-Fetch-Site", "same-site")
		if got := confirm(r); got != http.StatusForbidden {
			t.Errorf("a page at %s confirmed for dana: %d", origin, got)
		}
	}
	if got := confirm(httptest.NewRequest(http.MethodPost, "/desktop/signin/confirm?code="+started.Code, nil)); got != http.StatusUnauthorized {
		t.Errorf("confirmed signed out: %d", got)
	}
	own := asUser(t, "/desktop/signin/confirm?code="+started.Code, "dana")
	own.Header.Set("Origin", "http://example.com")
	own.Header.Set("Sec-Fetch-Site", "same-origin")
	if got := confirm(own); got != http.StatusOK {
		t.Fatalf("dana's confirm from the page itself: %d", got)
	}

	w = claim("app-secret")
	var got struct {
		Cookie struct{ Name, Value string }
	}
	json.Unmarshal(w.Body.Bytes(), &got)
	if w.Code != http.StatusOK || got.Cookie.Name != auth_cookie_name {
		t.Fatalf("claim: %d %s", w.Code, w.Body.String())
	}
	if user, ok := AuthValidateSession(RootDB, got.Cookie.Value); !ok || user != "dana" {
		t.Errorf("the session is %q %v, want dana's", user, ok)
	}
	if w := claim("app-secret"); w.Code != http.StatusGone {
		t.Errorf("a second claim got %d, want 410", w.Code)
	}
}

// The bridge socket is cookie-authenticated, so a page that could open it
// would become the person's desktop. A native client sends no Origin; a page
// in a browser must be this server's own origin, or the desktop app's loopback
// window with the header its proxy stamps.
func TestOnlyTheServersOwnPageOrTheDesktopAppOpensTheBridgeSocket(t *testing.T) {
	cases := []struct {
		name, host, origin string
		proxied, want      bool
	}{
		{"native client, no Origin", "gohort.example.test", "", false, true},
		{"the server's own page", "gohort.example.test:8181", "http://gohort.example.test:8181", false, true},
		{"the desktop app's window", "gohort.example.test", "http://127.0.0.1:5173", true, true},
		{"a page on another port of the server's host", "gohort.example.test", "http://gohort.example.test:8888", false, false},
		{"a page on another port, server on a port", "gohort.example.test:8181", "http://gohort.example.test:9000", false, false},
		{"a local page, server on loopback", "127.0.0.1:8181", "http://127.0.0.1:5173", false, false},
		{"a local page, server elsewhere", "gohort.example.test", "http://localhost:3000", false, false},
		{"a sandboxed or file page", "gohort.example.test", "null", false, false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodGet, "/api/desktop/ws", nil)
		r.Host = c.host
		if c.origin != "" {
			r.Header.Set("Origin", c.origin)
		}
		if c.proxied {
			r.Header.Set(desktopProxyHeader, "gohort-desktop")
		}
		if got := desktopCheckOrigin(r); got != c.want {
			t.Errorf("%s: allowed=%v, want %v", c.name, got, c.want)
		}
	}
}

// Starting a desktop sign-in needs no account, and the waiting sign-ins share
// one table, so one address may start only so many: from one address the
// table was kept full for everyone. Another address is not held up by it.
func TestDesktopSigninStartsAreLimitedPerAddress(t *testing.T) {
	prev := desktopSigninPerSource
	desktopSigninPerSource = NewRateLimiter(10, 10*time.Minute)
	t.Cleanup(func() { desktopSigninPerSource = prev })
	start := func(addr string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/desktop/signin/start",
			strings.NewReader(`{"challenge":"`+desktopsignin.Challenge("s-"+addr)+`"}`))
		r.RemoteAddr = addr + ":5000"
		w := httptest.NewRecorder()
		handleDesktopSigninStart(w, r)
		return w.Code
	}
	for i := 0; i < 10; i++ {
		if code := start("198.51.100.7"); code != http.StatusOK {
			t.Fatalf("start %d from one address answered %d", i+1, code)
		}
	}
	if code := start("198.51.100.7"); code != http.StatusTooManyRequests {
		t.Errorf("the eleventh start from one address answered %d, want 429", code)
	}
	if code := start("198.51.100.8"); code != http.StatusOK {
		t.Errorf("another address was held up: %d", code)
	}
}

// The desktop app's pages are drawn with the static cut fade, keyed on the
// same check that tells the desktop app apart from a browser on the same
// account (DesktopClientUser), so a browser keeps the scroll-timeline fade.
func TestTheDesktopAppGetsTheStaticCutFade(t *testing.T) {
	src, err := os.ReadFile("dashboard.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(src), `ui.RegisterStaticCutFade(func(r *http.Request) bool { return DesktopClientUser(r) != "" })`) {
		t.Error("the desktop app's pages are not drawn with the static cut fade")
	}
}
