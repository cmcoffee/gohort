package oauthsrv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/notices"
)

// testVerifier is the PKCE verifier testChallenge is the S256 hash of.
const testVerifier = "verifier-for-the-gohort-oauth-tests-0123456789"

// approvedCode sets up a site, runs alice through a sign-in, approves it with
// an MCP key, and returns the client, the code and the key.
func approvedCode(t *testing.T) (client, codeStr string, key AccountToken) {
	t.Helper()
	client = signinSite(t)
	codeStr, key = newCode(t, client)
	return client, codeStr, key
}

// newCode is another approved sign-in for client on the same site.
func newCode(t *testing.T, client string) (string, AccountToken) {
	t.Helper()
	loc := authorizeAs("alice", goodParams(client)).Header().Get("Location")
	key := MintAccountTokenScoped("alice", "Desk Assistant", &TokenScope{Features: KeyKindDoors(KeyKindMCP)})
	to, err := Approve(strings.TrimPrefix(loc, ConsentPath+"?req="), "alice", key)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	return u.Query().Get("code"), key
}

// pairFor exchanges code and fails the test unless it works.
func pairFor(t *testing.T, client, codeStr string) (access, refresh string) {
	t.Helper()
	w, m := tokenPost(exchange(client, codeStr))
	access, _ = m["access_token"].(string)
	refresh, _ = m["refresh_token"].(string)
	if w.Code != http.StatusOK || access == "" || refresh == "" {
		t.Fatalf("exchange: %d %v", w.Code, m)
	}
	return access, refresh
}

func tokenPost(form url.Values) (*httptest.ResponseRecorder, map[string]any) {
	r := httptest.NewRequest(http.MethodPost, Prefix+"token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	Token(w, r)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w, m
}

func exchange(client, code string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {client},
		"redirect_uri": {"https://client.example/cb"}, "code_verifier": {testVerifier}}
}

// keyFor is the key a bearer token reaches, as every door reads it.
func keyFor(secret string) *AccountToken {
	r := httptest.NewRequest(http.MethodGet, "/mcp/", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	return AccountTokenFromRequest(r)
}

// A code is exchanged once, by its client, at its address, with its
// verifier, for a pair whose access token is the key wherever a key is read.
func TestACodeBecomesTokensForTheKey(t *testing.T) {
	client, first, key := approvedCode(t)
	for name, change := range map[string]func(url.Values){
		"another client":   func(f url.Values) { f.Set("client_id", "gc_other") },
		"another address":  func(f url.Values) { f.Set("redirect_uri", "https://client.example/other") },
		"another resource": func(f url.Values) { f.Set("resource", "https://gohort.example/mcp/app/wx") },
		"a wrong verifier": func(f url.Values) { f.Set("code_verifier", strings.Repeat("a", 43)) },
		"no verifier":      func(f url.Values) { f.Del("code_verifier") },
	} {
		c, _ := newCode(t, client)
		f := exchange(client, c)
		change(f)
		if w, m := tokenPost(f); w.Code != http.StatusBadRequest || m["error"] == nil {
			t.Errorf("%s: %d %v", name, w.Code, m)
		}
		if w, _ := tokenPost(exchange(client, c)); w.Code == http.StatusOK {
			t.Errorf("%s: the code still worked after a failed exchange", name)
		}
	}
	var stale code
	c, _ := newCode(t, client)
	RootDB.Get(codesTable, codeKey(c), &stale)
	stale.Expires = time.Now().Add(-time.Second)
	RootDB.Set(codesTable, codeKey(c), stale)
	if w, _ := tokenPost(exchange(client, c)); w.Code != http.StatusBadRequest {
		t.Errorf("an expired code: %d", w.Code)
	}

	w, m := tokenPost(exchange(client, first))
	access, _ := m["access_token"].(string)
	refresh, _ := m["refresh_token"].(string)
	if w.Code != http.StatusOK || m["token_type"] != "Bearer" || m["expires_in"] != float64(3600) ||
		!strings.HasPrefix(access, accessPrefix) || !strings.HasPrefix(refresh, refreshPrefix) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("exchange: %d %v", w.Code, m)
	}
	if k := keyFor(access); k == nil || k.ID != key.ID || k.Owner != "alice" || k.Scope.Kind() != KeyKindMCP {
		t.Errorf("the access token is not the key: %+v", k)
	}
	if keyFor(refresh) != nil {
		t.Error("a refresh token opens a door")
	}
	if w, _ := tokenPost(exchange(client, first)); w.Code != http.StatusBadRequest {
		t.Errorf("a code was exchanged twice: %d", w.Code)
	}
	var g grant
	if RootDB.Get(accessTable, access, &g) {
		t.Error("an access token is stored as itself")
	}
	if res, ok := AccessResource(withBearer(access)); !ok || res != "https://gohort.example/mcp" {
		t.Errorf("the token's resource: %q %v", res, ok)
	}
}

func withBearer(secret string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/mcp/", nil)
	r.Header.Set("Authorization", "Bearer "+secret)
	return r
}

// A refresh gives a new pair; a retry within the grace gets the same pair;
// a used token after that revokes the key and tells its owner.
func TestARefreshTokenIsUsedOnce(t *testing.T) {
	client, code, key := approvedCode(t)
	_, first := pairFor(t, client, code)
	ref := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first}, "client_id": {client}}

	if w, m := tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first}, "client_id": {"gc_other"}}); w.Code != http.StatusBadRequest {
		t.Errorf("another client refreshed: %d %v", w.Code, m)
	}
	w, m1 := tokenPost(ref)
	if w.Code != http.StatusOK || m1["refresh_token"] == first || m1["access_token"] == nil {
		t.Fatalf("refresh: %d %v", w.Code, m1)
	}
	if k := keyFor(m1["access_token"].(string)); k == nil || k.ID != key.ID {
		t.Error("the refreshed access token is not the key")
	}
	if _, again := tokenPost(ref); again["access_token"] != m1["access_token"] || again["refresh_token"] != m1["refresh_token"] {
		t.Errorf("a retry within the grace got another pair: %v", again)
	}
	var rec refreshRecord
	RootDB.Get(refreshTable, tokenKey(first), &rec)
	rec.Used = time.Now().Add(-refreshGrace - time.Second)
	RootDB.Set(refreshTable, tokenKey(first), rec)
	if w, _ := tokenPost(ref); w.Code != http.StatusBadRequest {
		t.Errorf("a used refresh token after the grace: %d", w.Code)
	}
	if keyAlive("alice", key.ID) || keyFor(m1["access_token"].(string)) != nil {
		t.Error("the key outlived its refresh token being used twice")
	}
	if _, m := tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {m1["refresh_token"].(string)}, "client_id": {client}}); m["error"] != "invalid_grant" {
		t.Errorf("the family's newest refresh token still works: %v", m)
	}
	if list := notices.List(RootDB, "alice"); len(list) == 0 || !strings.Contains(list[0].Title, "revoked") {
		t.Errorf("alice was not told: %+v", list)
	}
}

// Everything ends with the key, and with the switch.
func TestTokensEndWithTheirKey(t *testing.T) {
	client, code, key := approvedCode(t)
	access, refresh := pairFor(t, client, code)
	RevokeAccountToken("alice", key.ID)
	if keyFor(access) != nil {
		t.Error("an access token outlived its key")
	}
	if _, m := tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}}); m["error"] != "invalid_grant" {
		t.Errorf("a refresh for a revoked key: %v", m)
	}

	client, code, _ = approvedCode(t)
	access, _ = pairFor(t, client, code)
	RootDB.Set(WebTable, SwitchKey, 0.0)
	InvalidateTunables()
	if keyFor(access) != nil {
		t.Error("an access token worked with sign-in switched off")
	}
	if w, _ := tokenPost(url.Values{"grant_type": {"refresh_token"}}); w.Code != http.StatusNotFound {
		t.Errorf("the token endpoint with sign-in off: %d", w.Code)
	}
}

// An hour on, an access token is nothing, and the sweep forgets it; a used
// refresh token keeps its record but not the pair it produced.
func TestTheSweepForgetsSpentTokens(t *testing.T) {
	client, code, _ := approvedCode(t)
	access, refresh := pairFor(t, client, code)
	var g grant
	RootDB.Get(accessTable, tokenKey(access), &g)
	g.Expires = time.Now().Add(-time.Minute)
	RootDB.Set(accessTable, tokenKey(access), g)
	if keyFor(access) != nil {
		t.Error("an expired access token still worked")
	}
	tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	sweepTokens(time.Now().Add(refreshGrace + time.Second))
	if RootDB.Get(accessTable, tokenKey(access), &g) {
		t.Error("the sweep kept an expired access token")
	}
	var rec refreshRecord
	if !RootDB.Get(refreshTable, tokenKey(refresh), &rec) || rec.Used.IsZero() || rec.Next != nil || rec.Grant.Family == "" {
		t.Errorf("a used refresh token after the sweep: %+v", rec)
	}
}

// keyEnds is when alice's key id ends now.
func keyEnds(t *testing.T, id string) time.Time {
	t.Helper()
	for _, k := range ListAccountTokens("alice") {
		if k.ID == id {
			ends, err := time.Parse(time.RFC3339, k.Expires)
			if err != nil {
				t.Fatalf("key %s has no readable end: %q", id, k.Expires)
			}
			return ends
		}
	}
	t.Fatalf("key %s is gone", id)
	return time.Time{}
}

// refreshEnds is when the refresh token secret stops working.
func refreshEnds(secret string) time.Time {
	var rec refreshRecord
	RootDB.Get(refreshTable, tokenKey(secret), &rec)
	return rec.Grant.Expires
}

// A refresh is the client in use: a key a sign-in made renews, and the new
// refresh token lasts exactly as long as the key now does, so a client in
// use never signs in again and one unused for the key's span has to. A key
// that does not renew keeps its end, and its refresh token ends with it.
func TestARefreshRenewsItsKey(t *testing.T) {
	client := signinSite(t)
	code, key := newCode(t, client)
	_, refresh := pairFor(t, client, code)
	if !refreshEnds(refresh).Equal(keyEnds(t, key.ID)) {
		t.Errorf("the first refresh token does not end with its key: %v vs %v", refreshEnds(refresh), keyEnds(t, key.ID))
	}

	// Two days from its end, made to renew by 30.
	if err := key.Shorten(time.Now().Add(48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := key.KeepAlive(30); err != nil {
		t.Fatal(err)
	}
	_, m := tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	next, _ := m["refresh_token"].(string)
	if next == "" {
		t.Fatalf("refresh: %v", m)
	}
	ends := keyEnds(t, key.ID)
	if left := time.Until(ends); left < 29*24*time.Hour || left > 31*24*time.Hour {
		t.Errorf("a refresh did not renew its key to 30 days: %v left", left)
	}
	if !refreshEnds(next).Equal(ends) {
		t.Errorf("the new refresh token does not end with the renewed key: %v vs %v", refreshEnds(next), ends)
	}

	// One that does not renew keeps its end through a refresh.
	code, fixed := newCode(t, client)
	_, refresh = pairFor(t, client, code)
	if err := fixed.Shorten(time.Now().Add(48 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	before := keyEnds(t, fixed.ID)
	_, m = tokenPost(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}})
	next, _ = m["refresh_token"].(string)
	if !keyEnds(t, fixed.ID).Equal(before) || !refreshEnds(next).Equal(before) {
		t.Errorf("a key that does not renew moved, or its refresh token outlives it: %v %v %v", before, keyEnds(t, fixed.ID), refreshEnds(next))
	}
}

// A code, or a refresh token, used twice at once still makes one pair: each
// was read, then spent, in two steps, so two requests could both read it
// unspent and both get tokens.
func TestACodeUsedTwiceAtOnceMakesOnePair(t *testing.T) {
	client, code, _ := approvedCode(t)
	const n = 16
	var wg sync.WaitGroup
	got := make([]map[string]any, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); _, got[i] = tokenPost(exchange(client, code)) }(i)
	}
	wg.Wait()
	refresh := ""
	pairs := 0
	for _, m := range got {
		if r, _ := m["refresh_token"].(string); r != "" {
			pairs++
			refresh = r
		}
	}
	if pairs != 1 {
		t.Fatalf("one code made %d pairs", pairs)
	}
	ref := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}, "client_id": {client}}
	access := map[string]bool{}
	var mu sync.Mutex
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, m := tokenPost(ref)
			if a, _ := m["access_token"].(string); a != "" {
				mu.Lock()
				access[a] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(access) != 1 {
		t.Errorf("one refresh token used at once made %d different pairs", len(access))
	}
}
