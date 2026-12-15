package oauthsrv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

const testChallenge = "GNAieU95wUaB8Wi3oq-Q3undmaQcjHvkboZB0bQA-cI"

// signinSite is a deployment with OAuth sign-in on, one person (alice) and
// one registered client, whose id it returns.
func signinSite(t *testing.T) string {
	t.Helper()
	site(t, true, "https://gohort.example")
	AuthSetUser(RootDB, "alice", "pw-alice-1", false)
	AuthSetUser(RootDB, "bob", "pw-bob-123", false)
	pendingMu.Lock()
	pending = map[string]Request{}
	pendingMu.Unlock()
	w := register(`{"client_name":"Desk Assistant","redirect_uris":["https://client.example/cb","http://127.0.0.1/callback"]}`)
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	id, _ := got["client_id"].(string)
	if id == "" {
		t.Fatalf("registration: %s", w.Body.String())
	}
	return id
}

// authorizeAs sends the browser of user ("" for nobody signed in) to
// /oauth/authorize with params.
func authorizeAs(user string, params url.Values) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, Prefix+"authorize?"+params.Encode(), nil)
	if user != "" {
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(RootDB, user)})
	}
	w := httptest.NewRecorder()
	Authorize(w, r)
	return w
}

func goodParams(client string) url.Values {
	return url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://client.example/cb"},
		"code_challenge": {testChallenge}, "code_challenge_method": {"S256"}, "state": {"st-1"}}
}

// A sign-in for an unknown client, or to an address its client did not
// register, stops on gohort's own page: an error is never sent to an address
// nobody checked.
func TestASignInToAnUncheckedAddressStopsHere(t *testing.T) {
	client := signinSite(t)
	for name, p := range map[string]url.Values{
		"unknown client":      {"response_type": {"code"}, "client_id": {"gc_nobody"}, "redirect_uri": {"https://client.example/cb"}},
		"unregistered":        {"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://attacker.example/cb"}},
		"https elsewhere":     {"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://client.example/other"}},
		"none with two known": {"response_type": {"code"}, "client_id": {client}},
	} {
		w := authorizeAs("alice", p)
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" {
			t.Errorf("%s: %d, location %q", name, w.Code, w.Header().Get("Location"))
		}
	}
}

// Once the address is known good, a bad request goes back to the client as
// the protocol says, carrying its state and this issuer.
func TestABadRequestGoesBackToTheClient(t *testing.T) {
	client := signinSite(t)
	for want, change := range map[string]func(url.Values){
		"unsupported_response_type": func(p url.Values) { p.Set("response_type", "token") },
		"invalid_request":           func(p url.Values) { p.Set("code_challenge_method", "plain") },
		"invalid_target":            func(p url.Values) { p.Set("resource", "https://elsewhere.example/mcp") },
	} {
		p := goodParams(client)
		change(p)
		w := authorizeAs("alice", p)
		loc, _ := url.Parse(w.Header().Get("Location"))
		if w.Code != http.StatusFound || loc.Host != "client.example" || loc.Query().Get("error") != want ||
			loc.Query().Get("state") != "st-1" || loc.Query().Get("iss") != "https://gohort.example" {
			t.Errorf("%s: %d %s", want, w.Code, w.Header().Get("Location"))
		}
	}
	p := goodParams(client)
	p.Del("code_challenge")
	if loc, _ := url.Parse(authorizeAs("alice", p).Header().Get("Location")); loc.Query().Get("error") != "invalid_request" {
		t.Errorf("no PKCE challenge: %v", loc)
	}
	SetFeatureAllowedUsers(RootDB, "mcp", []string{"bob"})
	if loc, _ := url.Parse(authorizeAs("alice", goodParams(client)).Header().Get("Location")); loc.Query().Get("error") != "access_denied" {
		t.Errorf("a person MCP is not enabled for: %v", loc)
	}
}

// Nobody signed in is sent to sign in and back to this same request; signed
// in, the person is sent to the consent page, which only they can open.
func TestASignInWaitsOnItsPerson(t *testing.T) {
	client := signinSite(t)
	p := goodParams(client)
	w := authorizeAs("", p)
	if want := "/login?next=" + url.QueryEscape(Prefix+"authorize?"+p.Encode()); w.Code != http.StatusFound || w.Header().Get("Location") != want {
		t.Errorf("not signed in: %d %q, want %q", w.Code, w.Header().Get("Location"), want)
	}
	p.Set("redirect_uri", "http://127.0.0.1:53111/callback") // a loopback address, any port
	p.Set("resource", "https://gohort.example/mcp/app/wx/")
	w = authorizeAs("alice", p)
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, ConsentPath+"?req=") {
		t.Fatalf("signed in: %d %q", w.Code, loc)
	}
	id := strings.TrimPrefix(loc, ConsentPath+"?req=")
	q, ok := Pending(id, "alice")
	if !ok || q.ClientName != "Desk Assistant" || q.RedirectHost() != "127.0.0.1:53111" || !q.ToThisComputer() ||
		q.Resource != "https://gohort.example/mcp/app/wx" || q.AppSlug != "wx" || q.State != "st-1" {
		t.Errorf("pending: %+v %v", q, ok)
	}
	if _, ok := Pending(id, "bob"); ok {
		t.Error("someone else saw the sign-in")
	}
	if _, err := Approve(id, "bob", MintAccountToken("bob", "x")); err == nil {
		t.Error("someone else approved the sign-in")
	}
	pendingMu.Lock()
	q.Expires = time.Now().Add(-time.Second)
	pending[id] = q
	pendingMu.Unlock()
	if _, ok := Pending(id, "alice"); ok {
		t.Error("an expired sign-in is still waiting")
	}
}

// Approving issues a single code for the key, kept by its hash, and sends the
// browser back with it; denying sends it back refused. Either ends the
// sign-in.
func TestApprovingIssuesACodeForTheKey(t *testing.T) {
	client := signinSite(t)
	start := func() string {
		loc := authorizeAs("alice", goodParams(client)).Header().Get("Location")
		return strings.TrimPrefix(loc, ConsentPath+"?req=")
	}
	id := start()
	if _, err := Approve(id, "alice", AccountToken{ID: "k", Owner: "alice", Token: "ght_x...y"}); err == nil {
		t.Error("approved with a key whose secret is already gone")
	}
	id = start()
	key := MintAccountToken("alice", "Desk Assistant")
	to, err := Approve(id, "alice", key)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	got := u.Query()
	if u.Host != "client.example" || got.Get("state") != "st-1" || got.Get("iss") != "https://gohort.example" || len(got.Get("code")) != 64 {
		t.Fatalf("redirect: %s", to)
	}
	var c code
	if RootDB.Get(codesTable, got.Get("code"), &c) {
		t.Error("the code is stored as itself")
	}
	if !RootDB.Get(codesTable, codeKey(got.Get("code")), &c) || c.KeyRef != key.StoreRef() || c.KeyID != key.ID ||
		c.Owner != "alice" || c.Challenge != testChallenge || c.Resource != "https://gohort.example/mcp" || c.ClientID != client {
		t.Errorf("stored code: %+v", c)
	}
	if cl, _ := loadClient(client); cl.Consented.IsZero() {
		t.Error("the client is not marked approved")
	}
	if _, err := Approve(id, "alice", MintAccountToken("alice", "again")); err == nil {
		t.Error("a sign-in was approved twice")
	}
	id = start()
	to, err = Deny(id, "alice")
	if u, _ := url.Parse(to); err != nil || u.Query().Get("error") != "access_denied" || u.Query().Get("state") != "st-1" {
		t.Errorf("deny: %s %v", to, err)
	}
	if _, ok := Pending(id, "alice"); ok {
		t.Error("a denied sign-in still waits")
	}
	RootDB.Set(codesTable, "stale", code{Expires: time.Now().Add(-time.Minute)})
	if n := sweepCodes(time.Now()); n != 1 || RootDB.Get(codesTable, codeKey(got.Get("code")), &c) == false {
		t.Errorf("the sweep took %d codes, or the live one", n)
	}
}

// One person cannot fill the sign-ins waiting: starting them on a client of
// their own filled the whole table, and everyone's were refused until they
// lapsed.
func TestOnePersonCannotFillTheSignIns(t *testing.T) {
	pendingMu.Lock()
	saved := pending
	pending = map[string]Request{}
	pendingMu.Unlock()
	t.Cleanup(func() { pendingMu.Lock(); pending = saved; pendingMu.Unlock() })
	later := time.Now().Add(time.Minute)
	for i := 0; i < maxPendingEach; i++ {
		if !hold(Request{ID: "a" + strings.Repeat("x", i), User: "a", Expires: later}) {
			t.Fatalf("sign-in %d of one person was refused", i+1)
		}
	}
	if hold(Request{ID: "a-over", User: "a", Expires: later}) {
		t.Error("one person held more sign-ins than their share")
	}
	if !hold(Request{ID: "b1", User: "b", Expires: later}) {
		t.Error("someone else was refused because one person filled the table")
	}
}
