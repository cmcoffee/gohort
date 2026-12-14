package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/gohort/core/notices"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestTokenScopeGrandfatherAndDeny(t *testing.T) {
	// Legacy key (nil Scope) — minted before scoping — must stay unrestricted,
	// or turning enforcement on breaks a live integration.
	legacy := &AccountToken{Owner: "u"}
	if !legacy.IsLegacyUnscoped() {
		t.Fatal("nil-scope token should read as legacy-unscoped")
	}
	if !legacy.AllowsFeature("openai") || !legacy.AllowsTarget("agent:x") {
		t.Error("legacy key must be unrestricted")
	}

	// A scoped key is deny-by-default: only what's listed passes.
	scoped := &AccountToken{Owner: "u", Scope: &TokenScope{
		Features: []string{"openai"},
		Targets:  []string{"worker", "agent:abc"},
	}}
	if scoped.IsLegacyUnscoped() {
		t.Error("a scoped key is not legacy")
	}
	if !scoped.AllowsFeature("openai") || scoped.AllowsFeature("webhook") {
		t.Error("feature allow-list wrong")
	}
	if !scoped.AllowsTarget("worker") || !scoped.AllowsTarget("agent:abc") {
		t.Error("listed targets should pass")
	}
	if scoped.AllowsTarget("agent:other") || scoped.AllowsTarget("channel:z") {
		t.Error("unlisted target must be denied")
	}

	// An empty (non-nil) scope denies everything — the deny-by-default new key.
	empty := &AccountToken{Owner: "u", Scope: &TokenScope{}}
	if empty.IsLegacyUnscoped() {
		t.Error("empty scope is explicit, not legacy")
	}
	if empty.AllowsFeature("openai") || empty.AllowsTarget("worker") {
		t.Error("empty scope must deny all")
	}

	// Matching is case/space-insensitive so "Worker" or " worker " don't leak.
	sp := &AccountToken{Scope: &TokenScope{Targets: []string{"Worker"}}}
	if !sp.AllowsTarget(" worker ") {
		t.Error("target match should fold case + trim space")
	}

	// nil receiver denies (never panics).
	var nilTok *AccountToken
	if nilTok.AllowsFeature("openai") || nilTok.AllowsTarget("worker") {
		t.Error("nil token must deny")
	}
}

// Three habits, one theme: a secret should not be readable from a log, should
// not be comparable a byte at a time, and should not last forever by default.
// --- F-05: the deployment key must not reach the access log -----------------

func TestAccessLogRedactsSecretQueryParams(t *testing.T) {
	// The access line deliberately keeps the query string, because the params
	// are usually what a 404 hinges on. That is also how the deployment-wide
	// API key — a blanket auth bypass — was being written to a file in
	// plaintext on every use.
	cases := []struct{ raw, want string }{
		{"key=s3cret", "key=REDACTED"},
		{"agent_id=abc&key=s3cret", "agent_id=abc&key=REDACTED"},
		{"KEY=s3cret", "KEY=REDACTED"},
		{"token=abc&session_id=keep", "token=REDACTED&session_id=keep"},
		{"api_key=a&access_token=b&secret=c", "api_key=REDACTED&access_token=REDACTED&secret=REDACTED"},
		// Untouched: these are the params the line exists for.
		{"agent_id=abc&format=json", "agent_id=abc&format=json"},
		{"", ""},
		// A name that merely contains "key" is not a secret.
		{"monkey=banana", "monkey=banana"},
	}
	for _, c := range cases {
		if got := redactQuerySecrets(c.raw); got != c.want {
			t.Errorf("redactQuerySecrets(%q) = %q, want %q", c.raw, got, c.want)
		}
	}
}

func TestAccessLogLineNeverCarriesTheKey(t *testing.T) {
	// The line the middleware actually emits, not just the helper it should be
	// calling. A test of redactQuerySecrets alone keeps passing if the log
	// line stops using it, which is exactly the regression worth catching.
	r := httptest.NewRequest("GET", "/api/live?key=s3cret-master-key&agent_id=abc", nil)
	line := accessLogPath(r)
	if strings.Contains(line, "s3cret-master-key") {
		t.Fatalf("the deployment key reached the access line: %q", line)
	}
	if !strings.Contains(line, "agent_id=abc") {
		t.Errorf("redaction ate a diagnostic param: %q", line)
	}
	if !strings.Contains(line, "/api/live") {
		t.Errorf("the path went missing: %q", line)
	}
	// No query at all stays untouched.
	if got := accessLogPath(httptest.NewRequest("GET", "/api/live", nil)); got != "/api/live" {
		t.Errorf("bare path changed: %q", got)
	}
}

func TestRedactionSurvivesAMalformedQuery(t *testing.T) {
	// Logged as close to what arrived as possible: the malformation is often
	// the thing being diagnosed.
	for _, raw := range []string{"=noname", "flag", "&&", "key", "key="} {
		if got := redactQuerySecrets(raw); strings.Contains(got, "REDACTED") && raw != "key=" {
			t.Errorf("redactQuerySecrets(%q) = %q — redacted something that is not a value", raw, got)
		}
	}
}

// --- F-11: constant-time comparisons ----------------------------------------

func TestEventMonitorTokenLookupIsExactAndScoped(t *testing.T) {
	// The token is the only thing guarding /api/operator/event/<token>, which
	// wakes an agent. Constant-time now; the behaviour must be unchanged.
	db := &DBase{Store: kvlite.MemStore()}
	SaveEventMonitor(db, EventMonitor{Owner: "dale", Name: "watch", Kind: EventKindWebhook, Token: "tok-abc"})
	SaveEventMonitor(db, EventMonitor{Owner: "dana", Name: "watch", Kind: EventKindWebhook, Token: "tok-xyz"})

	if m, ok := FindEventMonitorByToken(db, "tok-abc"); !ok || m.Owner != "dale" {
		t.Errorf("exact token did not resolve: %+v ok=%v", m, ok)
	}
	for _, bad := range []string{"", "tok-ab", "tok-abcd", "TOK-ABC", "nope"} {
		if _, ok := FindEventMonitorByToken(db, bad); ok {
			t.Errorf("token %q was accepted", bad)
		}
	}
}

// --- F-14: account tokens can expire, and record being used -----------------

func acctFixture(t *testing.T) {
	t.Helper()
	prev := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prev })
}

// keyLifetime sets the admin's API key lifetime, in days, for one test.
func keyLifetime(t *testing.T, days float64) {
	t.Helper()
	tdb := &DBase{Store: kvlite.MemStore()}
	tdb.Set(WebTable, tuneAccountKeyLifetime, days)
	SetTunablesDB(tdb)
	t.Cleanup(func() { SetTunablesDB(nil) })
}

func daysLeft(t *testing.T, tok AccountToken) int {
	t.Helper()
	deadline, err := time.Parse(time.RFC3339, tok.Expires)
	if err != nil {
		t.Fatalf("no readable deadline: %q", tok.Expires)
	}
	return int(time.Until(deadline).Hours()/24 + 0.5)
}

func storedToken(tok AccountToken) AccountToken {
	var got AccountToken // fresh: gob leaves a reused struct's old values
	RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &got)
	return got
}

// How long a key lives is the admin's setting: a new key gets it, and with
// the setting at 0 keys never expire.
func TestANewKeyLivesAsLongAsTheAdminSays(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 30)
	if d := daysLeft(t, MintAccountTokenScoped("dale", "laptop", &TokenScope{})); d != 30 {
		t.Errorf("a new key has %d days, want the admin's 30", d)
	}
	keyLifetime(t, 0)
	if tok := MintAccountTokenScoped("dale", "laptop", &TokenScope{}); tok.Expires != "" {
		t.Errorf("with no lifetime set a key should not expire, got %q", tok.Expires)
	}
}

// Its owner chooses a key's life, within the admin's longest: a shorter one
// is kept, a longer one or none is cut to the longest, and none is granted
// only while the admin allows keys that never expire.
func TestAKeysOwnerChoosesItsLifeWithinTheAdminsLongest(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 90)
	if d := daysLeft(t, MintAccountTokenExpiring("dale", "a", &TokenScope{}, 30*24*time.Hour)); d != 30 {
		t.Errorf("a key asked for 30 days got %d", d)
	}
	if d := daysLeft(t, MintAccountTokenExpiring("dale", "b", &TokenScope{}, 365*24*time.Hour)); d != 90 {
		t.Errorf("a key asked for a year got %d days, want the admin's 90", d)
	}
	if d := daysLeft(t, MintAccountTokenExpiring("dale", "c", &TokenScope{}, 0)); d != 90 {
		t.Errorf("a key asked to never expire got %d days, want the admin's 90", d)
	}
	keyLifetime(t, 0)
	if tok := MintAccountTokenExpiring("dale", "d", &TokenScope{}, 0); tok.Expires != "" {
		t.Errorf("with no longest set, never should be granted, got %q", tok.Expires)
	}
	if d := daysLeft(t, MintAccountTokenExpiring("dale", "e", &TokenScope{}, 365*24*time.Hour)); d != 365 {
		t.Errorf("with no longest set, a year should be kept, got %d days", d)
	}
}

// A key's life can be brought closer, never pushed out: more time is a new key.
func TestAKeyCanBeShortenedNotExtended(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 90)
	tok := MintAccountTokenExpiring("dale", "k", &TokenScope{}, 30*24*time.Hour)
	in := func(days int) time.Time { return time.Now().UTC().Add(time.Duration(days) * 24 * time.Hour) }
	if err := (AccountToken{Owner: "dale", ID: tok.ID}.Shorten(in(60))); err == nil {
		t.Error("a key due in 30 days was pushed out to 60")
	}
	if err := (AccountToken{Owner: "dale", ID: tok.ID}.Shorten(time.Now().Add(-time.Minute))); err == nil {
		t.Error("a deadline in the past was taken; that is a revoke")
	}
	if err := (AccountToken{Owner: "someone-else", ID: tok.ID}.Shorten(in(7))); err == nil {
		t.Error("another person shortened this key")
	}
	if err := (AccountToken{Owner: "dale", ID: tok.ID}.Shorten(in(7))); err != nil {
		t.Fatalf("shortening to 7 days: %v", err)
	}
	if d := daysLeft(t, storedToken(tok)); d != 7 {
		t.Errorf("the shortened key has %d days, want 7", d)
	}
	if _, ok := lookupAccountTokenOwner(tok.Token); !ok {
		t.Error("the shortened key stopped working early")
	}

	keyLifetime(t, 0)
	forever := MintAccountTokenExpiring("dale", "forever", &TokenScope{}, 0)
	if err := (AccountToken{Owner: "dale", ID: forever.ID}.Shorten(in(365))); err != nil {
		t.Fatalf("a key with no deadline could not be given one: %v", err)
	}
	if d := daysLeft(t, storedToken(forever)); d != 365 {
		t.Errorf("the key that never expired now has %d days, want 365", d)
	}
}

// A key from before the setting (no deadline, or a later one than it allows)
// is brought within it when it is next used, counted from then, and keeps
// working: nobody is logged out the moment the setting changes. A sooner
// deadline is left alone.
func TestExistingKeysAreBroughtWithinTheLifetime(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 0)
	legacy := MintAccountToken("dale", "legacy")
	long := MintAccountTokenExpiring("dale", "long", &TokenScope{}, 365*24*time.Hour)
	short := MintAccountTokenExpiring("dale", "short", &TokenScope{}, 5*24*time.Hour)

	keyLifetime(t, 90)
	for _, tok := range []AccountToken{legacy, long, short} {
		if owner, ok := lookupAccountTokenOwner(tok.Token); !ok || owner != "dale" {
			t.Fatalf("%s stopped working when the lifetime was set", tok.Name)
		}
	}
	if d := daysLeft(t, storedToken(legacy)); d != 90 {
		t.Errorf("a key with no deadline got %d days, want 90 from now", d)
	}
	if d := daysLeft(t, storedToken(long)); d != 90 {
		t.Errorf("a key due in a year got %d days, want cut to 90", d)
	}
	if d := daysLeft(t, storedToken(short)); d != 5 {
		t.Errorf("a key due sooner was moved to %d days", d)
	}
}

// The account page's list sweeps first, so it shows the deadline that
// applies to a key nobody has used since the setting changed.
func TestTheSweepShowsTheLifetimeDeadline(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 0)
	MintAccountToken("dale", "idle")
	keyLifetime(t, 60)
	SweepExpiredAccountTokens()
	list := ListAccountTokens("dale")
	if len(list) != 1 || daysLeft(t, list[0]) != 60 {
		t.Fatalf("the listed key should show 60 days: %+v", list)
	}
}

func TestExpiredTokenStopsAuthenticating(t *testing.T) {
	acctFixture(t)
	tok := MintAccountTokenExpiring("dale", "short", &TokenScope{}, time.Hour)
	if _, ok := lookupAccountTokenOwner(tok.Token); !ok {
		t.Fatal("fixture: the key should start valid")
	}

	// Move its deadline into the past.
	var stored AccountToken
	RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &stored)
	stored.Expires = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	RootDB.Set(accountTokenTable, accountTokenKey(tok.Token), stored)

	if _, ok := lookupAccountTokenOwner(tok.Token); ok {
		t.Error("an expired key still authenticates")
	}
	if AccountTokenFromRequest(reqWithKey(tok.Token)) != nil {
		t.Error("an expired key still resolves to a scope record")
	}
	// Removed on sight, so a sweep that has not run is never the difference
	// between valid and not.
	if RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &stored) {
		t.Error("the expired key was left in the store")
	}
}

func TestUnparseableDeadlineFailsClosed(t *testing.T) {
	tok := &AccountToken{Expires: "not-a-date"}
	if !tok.Expired() {
		t.Error("a corrupt deadline must read as expired, not as immortal")
	}
}

func TestUsingATokenRecordsIt(t *testing.T) {
	// Nothing wrote LastSeen before, so every key read as never-used and the
	// question that makes expiry actionable had no answer.
	acctFixture(t)
	tok := MintAccountTokenScoped("dale", "laptop", &TokenScope{})

	var before AccountToken
	RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &before)
	if before.LastSeen != "" {
		t.Fatal("fixture: a fresh key should not look used")
	}

	lookupAccountTokenOwner(tok.Token)

	var after AccountToken
	RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &after)
	if after.LastSeen == "" {
		t.Fatal("using a key did not record it")
	}
	// Second use inside the interval must not write again — the whole point of
	// the lazy write is that authentication stays a single Get.
	stamp := after.LastSeen
	lookupAccountTokenOwner(tok.Token)
	RootDB.Get(accountTokenTable, accountTokenKey(tok.Token), &after)
	if after.LastSeen != stamp {
		t.Error("LastSeen was rewritten on a second use inside the interval")
	}
}

func TestExpirySweepIsOwnerSafe(t *testing.T) {
	acctFixture(t)
	live := MintAccountTokenScoped("dale", "live", &TokenScope{})
	dead := MintAccountTokenExpiring("dale", "dead", &TokenScope{}, time.Hour)

	var d AccountToken
	RootDB.Get(accountTokenTable, accountTokenKey(dead.Token), &d)
	d.Expires = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	RootDB.Set(accountTokenTable, accountTokenKey(dead.Token), d)

	if n := SweepExpiredAccountTokens(); n != 1 {
		t.Fatalf("expected 1 key swept, got %d", n)
	}
	if _, ok := lookupAccountTokenOwner(live.Token); !ok {
		t.Error("the sweep took a key that had not expired")
	}
}

func reqWithKey(secret string) *http.Request {
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("X-API-Key", secret)
	return r
}

// A personal access token used to be the store KEY, and the record carried it
// too, so anyone holding a copy of the database held every user's keys. It is
// stored as a hash now; the record keeps only the masked hint.
func TestAccountTokenStoredHashed(t *testing.T) {
	acctFixture(t)
	tok := MintAccountTokenScoped("user1", "laptop", &TokenScope{})
	for _, key := range RootDB.Keys(accountTokenTable) {
		if strings.Contains(key, tok.Token) {
			t.Fatalf("store key holds the secret: %q", key)
		}
		var rec AccountToken
		RootDB.Get(accountTokenTable, key, &rec)
		if strings.Contains(rec.Token, tok.Token) {
			t.Fatalf("stored record holds the secret: %q", rec.Token)
		}
	}
	if owner, ok := lookupAccountTokenOwner(tok.Token); !ok || owner != "user1" {
		t.Fatal("a hashed key no longer authenticates")
	}
	// The hash itself is not a credential.
	if _, ok := lookupAccountTokenOwner(accountTokenKey(tok.Token)); ok {
		t.Fatal("presenting the stored hash authenticated")
	}
	list := ListAccountTokens("user1")
	if len(list) != 1 || list[0].Token == tok.Token || list[0].Token == "" {
		t.Fatalf("list should show a masked hint, got %+v", list)
	}
}

// A key written before hashing (keyed by its raw secret) keeps working, and
// its first use, or the account page's sweep, moves it onto the hash.
func TestLegacyRawTokenIsRehashed(t *testing.T) {
	acctFixture(t)
	secret := "ght_" + strings.Repeat("ab", 24)
	RootDB.Set(accountTokenTable, secret, AccountToken{ID: "old1", Owner: "user1", Token: secret})
	if owner, ok := lookupAccountTokenOwner(secret); !ok || owner != "user1" {
		t.Fatal("a legacy key stopped working")
	}
	var rec AccountToken
	if RootDB.Get(accountTokenTable, secret, &rec) {
		t.Fatal("the raw-keyed row survived its first use")
	}
	if !RootDB.Get(accountTokenTable, accountTokenKey(secret), &rec) || rec.Token == secret {
		t.Fatalf("the rehashed row is missing or still holds the secret: %+v", rec)
	}

	other := "ght_" + strings.Repeat("cd", 24)
	RootDB.Set(accountTokenTable, other, AccountToken{ID: "old2", Owner: "user1", Token: other})
	SweepExpiredAccountTokens()
	if RootDB.Get(accountTokenTable, other, &rec) {
		t.Fatal("the sweep left a raw-keyed row")
	}
	if _, ok := lookupAccountTokenOwner(other); !ok {
		t.Fatal("a swept legacy key stopped working")
	}
}

// The desktop websocket took any key its validators recognized, so a token its
// owner scoped to the /v1 endpoint could open the tool bridge and announce
// tools into the owner's agents. A scoped token has to name the desktop.
func TestScopedTokenNeedsDesktopFeature(t *testing.T) {
	acctFixture(t)
	narrow := MintAccountTokenScoped("user1", "v1 only", &TokenScope{Features: []string{"openai"}})
	wide := MintAccountTokenScoped("user1", "desktop", &TokenScope{Features: []string{desktopBridgeFeatureKey}})
	legacy := MintAccountToken("user1", "old")

	if u := DesktopBridgeUserOf(reqWithKey(narrow.Token)); u != "" {
		t.Errorf("a key scoped away from the desktop opened the bridge as %q", u)
	}
	if u := DesktopBridgeUserOf(reqWithKey(wide.Token)); u != "user1" {
		t.Errorf("a key scoped for the desktop was refused (%q)", u)
	}
	if u := DesktopBridgeUserOf(reqWithKey(legacy.Token)); u != "user1" {
		t.Errorf("a legacy unscoped key was refused (%q)", u)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Gohort-Desktop-Client-Key", narrow.Token)
	if u := DesktopClientUser(r); u != "" {
		t.Errorf("a key scoped away from the desktop reached the client-tool surface as %q", u)
	}
}

// A key scoped before its agent list bound MCP reached every agent with
// "Reachable over MCP" on. The first time it is seen after the change, the
// agents it reached are listed on it, so the allow-list takes nothing away.
// A key that cannot use MCP gains nothing; a new key is born bound.
func TestAnOlderScopedKeyKeepsTheAgentsItReachedOverMCP(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 0)
	saved := ListExternalReachableAgentsFn
	ListExternalReachableAgentsFn = func(db Database, owner string, granted func(string) bool) []ExternalAgentInfo {
		return []ExternalAgentInfo{{ID: "a1"}, {ID: "a2"}}
	}
	t.Cleanup(func() { ListExternalReachableAgentsFn = saved })

	mcpKey := MintAccountTokenExpiring("dale", "desktop", &TokenScope{Features: []string{"mcp"}, Targets: []string{"agent:a1"}}, 0)
	v1Key := MintAccountTokenExpiring("dale", "voice", &TokenScope{Features: []string{"openai"}, Targets: []string{"worker"}}, 0)
	if _, ok := lookupAccountTokenOwner(mcpKey.Token); !ok {
		t.Fatal("the older MCP key stopped working")
	}
	got := storedToken(mcpKey).Scope
	if !got.AgentsBindMCP || strings.Join(got.Targets, ",") != "agent:a1,agent:a2" {
		t.Errorf("the MCP key should list what it reached, once: %+v", got)
	}
	lookupAccountTokenOwner(v1Key.Token)
	if got := storedToken(v1Key).Scope; !got.AgentsBindMCP || strings.Join(got.Targets, ",") != "worker" {
		t.Errorf("a key that cannot use MCP gained targets: %+v", got)
	}
	// A key that opens the Model API as well is left as it was: listing the
	// agents it reached over MCP would open them over /v1 too.
	both := MintAccountTokenExpiring("user1", "both", &TokenScope{Features: []string{"mcp", "openai"}, Targets: []string{"agent:a1"}}, 0)
	lookupAccountTokenOwner(both.Token)
	if got := storedToken(both).Scope; got.AgentsBindMCP || strings.Join(got.Targets, ",") != "agent:a1" {
		t.Errorf("a key with the Model API as well gained targets: %+v", got)
	}
	if !MintAccountTokenScoped("dale", "new", &TokenScope{}).Scope.AgentsBindMCP {
		t.Error("a new key should be born with its list binding MCP")
	}
	legacy := MintAccountToken("dale", "old")
	lookupAccountTokenOwner(legacy.Token)
	if storedToken(legacy).Scope != nil {
		t.Error("a key from before scoping was given a scope")
	}
}

// Per-key MCP tool scope. The interesting cases are all about the difference
// between "not narrowed" and "narrowed to nothing" — a distinction that has to
// survive the wire, or existing keys lose every tool the day the field ships.

func TestToolScopeDistinguishesUnsetFromEmpty(t *testing.T) {
	// A key written before tool scoping: scope exists, Tools does not.
	legacy := &AccountToken{Scope: &TokenScope{Features: []string{"mcp"}}}
	if !legacy.AllowsTool("ask_agent") {
		t.Error("a scoped key with no tools list must NOT be narrowed — it predates the field")
	}
	// A key narrowed to nothing: explicit, and means nothing.
	none := &AccountToken{Scope: &TokenScope{Tools: &[]string{}}}
	if none.AllowsTool("ask_agent") {
		t.Error("an explicitly empty tools list must deny; otherwise unticking everything silently means 'all'")
	}
	// Narrowed to one.
	one := &AccountToken{Scope: &TokenScope{Tools: &[]string{"ask_agent"}}}
	if !one.AllowsTool("ask_agent") || one.AllowsTool("list_agents") {
		t.Error("a narrowed key must allow exactly what it lists")
	}
	// The pre-scoping grandfather still wins over everything.
	if !(&AccountToken{}).AllowsTool("anything") {
		t.Error("a nil scope is legacy-unrestricted")
	}
	if (*AccountToken)(nil).AllowsTool("ask_agent") {
		t.Error("a nil token allows nothing")
	}
}

// The two states must be distinguishable after a round trip, or the whole
// scheme collapses into "empty means all" on the next save.
func TestToolScopeSurvivesJSON(t *testing.T) {
	empty := &[]string{}
	for _, c := range []struct {
		name  string
		scope TokenScope
		allow bool
	}{
		{"unset", TokenScope{}, true},
		{"empty", TokenScope{Tools: empty}, false},
		{"listed", TokenScope{Tools: &[]string{"ask_agent"}}, true},
	} {
		raw, err := json.Marshal(AccountToken{Scope: &c.scope})
		if err != nil {
			t.Fatal(err)
		}
		var back AccountToken
		if err := json.Unmarshal(raw, &back); err != nil {
			t.Fatal(err)
		}
		if got := back.AllowsTool("ask_agent"); got != c.allow {
			t.Errorf("%s: after round trip AllowsTool = %v, want %v (json: %s)", c.name, got, c.allow, raw)
		}
	}
}

// A key for people outside gohort opens the Model API and reaches agents,
// whatever else is ticked on it: never MCP, the desktop bridge, an app's agent,
// a raw model tier or a channel, any of which would hand a stranger the
// owner's account without a store of their own.
func TestAnOutsideKeyOpensOneDoorToAgentsOnly(t *testing.T) {
	tok := &AccountToken{Owner: "u", Scope: &TokenScope{
		Outside:  true,
		Features: []string{"openai", "mcp", "desktop", "app:servitor"},
		Targets:  []string{"agent:abc", "worker", "lead", "channel:z"},
	}}
	if !tok.ForOutsideAudience() {
		t.Fatal("the key does not read as for people outside")
	}
	if !tok.AllowsFeature("openai") {
		t.Error("the Model API is closed to it")
	}
	for _, f := range []string{"mcp", "desktop", "app:servitor"} {
		if tok.AllowsFeature(f) {
			t.Errorf("it opens %q", f)
		}
	}
	if !tok.AllowsTarget("agent:abc") {
		t.Error("its listed agent is closed to it")
	}
	for _, target := range []string{"worker", "lead", "channel:z"} {
		if tok.AllowsTarget(target) {
			t.Errorf("it reaches %q", target)
		}
	}
	// Everything else is untouched.
	if (&AccountToken{Scope: &TokenScope{Features: []string{"mcp"}}}).ForOutsideAudience() || (&AccountToken{}).ForOutsideAudience() {
		t.Error("an ordinary or legacy key reads as for people outside")
	}
}

// A key's kind is read off what it holds, so a key written before keys had
// kinds has one, or reads as several.
func TestAKeysKindIsReadOffWhatItHolds(t *testing.T) {
	for _, c := range []struct {
		name  string
		scope *TokenScope
		want  string
	}{
		{"legacy unrestricted", nil, KeyKindSeveral},
		{"nothing yet", &TokenScope{}, ""},
		{"agents", &TokenScope{Features: []string{"openai"}, Targets: []string{"agent:a1"}}, KeyKindAgents},
		{"agents, none ticked", &TokenScope{Features: []string{"openai"}}, KeyKindAgents},
		{"an app", &TokenScope{Features: []string{"openai", "app:servitor"}}, KeyKindAgents},
		{"channel", &TokenScope{Features: []string{"openai"}, Targets: []string{"channel:c"}}, KeyKindAgents},
		{"mcp", &TokenScope{Features: []string{"mcp"}, Targets: []string{"agent:a1"}}, KeyKindMCP},
		// A raw-models key from before opens nothing now, and reads as no kind.
		{"raw models, from before", &TokenScope{Features: []string{"models", "openai"}, Targets: []string{"worker"}}, ""},
		{"proxy only, from before", &TokenScope{Features: []string{"models"}}, ""},
		// The Model API's door with a tier it no longer serves: an agents key
		// reaching nothing.
		{"tiers before Model access", &TokenScope{Features: []string{"openai"}, Targets: []string{"lead"}}, KeyKindAgents},
		{"desktop", &TokenScope{Features: []string{"desktop"}}, KeyKindDesktop},
		{"outside", &TokenScope{Features: []string{"openai"}, Targets: []string{"agent:a1"}, Outside: true}, KeyKindOutside},
		{"api and mcp", &TokenScope{Features: []string{"openai", "mcp"}, Targets: []string{"agent:a1"}}, KeyKindSeveral},
		{"tiers and agents", &TokenScope{Features: []string{"openai"}, Targets: []string{"worker", "agent:a1"}}, KeyKindAgents},
		{"mcp and desktop", &TokenScope{Features: []string{"mcp", "desktop"}}, KeyKindSeveral},
	} {
		if got := c.scope.Kind(); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	for _, k := range []string{KeyKindAgents, KeyKindMCP, KeyKindDesktop, KeyKindOutside} {
		if got := (&TokenScope{Features: KeyKindDoors(k), Outside: k == KeyKindOutside}).Kind(); got != k {
			t.Errorf("a key holding only %s's doors reads as %q", k, got)
		}
	}
}

// The administrator's Desktop bridge grant governs every way the desktop app
// comes in. It was asked of personal tokens alone, so a user left off a saved
// list still lent their computer by signing in to the app, or with the key the
// app is handed on sign-in.
func TestTheDesktopGrantGovernsTheSignedInApp(t *testing.T) {
	acctFixture(t)
	prevAuth := AuthDB
	AuthDB = func() Database { return RootDB }
	t.Cleanup(func() { AuthDB = prevAuth })
	RootDB.Set(AuthTable, "user:user1", AuthUser{Username: "user1"})
	session := AuthCreateSession(RootDB, "user1")
	desktopKey, _ := MintDesktopKey("user1")
	scoped := MintAccountTokenScoped("user1", "desktop", &TokenScope{Features: []string{desktopBridgeFeatureKey}})

	signedIn := func() *http.Request {
		r := httptest.NewRequest("GET", "/api/desktop/ws", nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: session})
		return r
	}
	client := func(key string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Gohort-Desktop-Client-Key", key)
		return r
	}
	// Granted to everyone until an administrator saves a list.
	if u := DesktopBridgeUserOf(signedIn()); u != "user1" {
		t.Fatalf("the signed-in app with no list saved: %q", u)
	}
	SetFeatureAllowedUsers(RootDB, desktopBridgeFeatureKey, []string{"someone-else"})
	if u := DesktopBridgeUserOf(signedIn()); u != "" {
		t.Errorf("the signed-in app of a user left off the list opened the bridge as %q", u)
	}
	if u := DesktopBridgeUserOf(reqWithKey(desktopKey)); u != "" {
		t.Errorf("the app's own key opened the bridge as %q", u)
	}
	if u := DesktopBridgeUserOf(reqWithKey(scoped.Token)); u != "" {
		t.Errorf("a desktop-scoped token opened the bridge as %q", u)
	}
	if u := DesktopClientUser(client(desktopKey)); u != "" {
		t.Errorf("the app's own key reached the client tools as %q", u)
	}
	SetFeatureAllowedUsers(RootDB, desktopBridgeFeatureKey, []string{"user1"})
	if u := DesktopBridgeUserOf(signedIn()); u != "user1" {
		t.Errorf("a granted user's signed-in app was refused (%q)", u)
	}
	if u := DesktopClientUser(client(desktopKey)); u != "user1" {
		t.Errorf("a granted user's app key was refused the client tools (%q)", u)
	}
}

// A peer's request is logged by its path alone: a search's query rides in
// the query string, and this instance keeps nothing of a peer's request.
func TestAccessLogKeepsNoPeerQuery(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/api/peer/v1/search?q=private+words&count=5", nil)
	if got := accessLogPath(r); got != "/api/peer/v1/search?..." {
		t.Errorf("a peer search logs %q, want its path and no query", got)
	}
	if got := accessLogPath(httptest.NewRequest(http.MethodGet, "/orchestrate/api/sessions?agent_id=a1", nil)); got != "/orchestrate/api/sessions?agent_id=a1" {
		t.Errorf("this instance's own request lost its query: %q", got)
	}
}

// What a key grants the external resolvers: the agents it lists. A key from
// before scoping lists none and is read by the retired "Reachable over MCP"
// switch instead, and no key grants nothing.
func TestAKeyGrantsWhatItListsAndAnOldKeyWhatTheOldSwitchSays(t *testing.T) {
	mcpAgentGateMu.Lock()
	saved := mcpAgentGate
	mcpAgentGateMu.Unlock()
	t.Cleanup(func() { RegisterMCPAgentGate(saved) })
	RegisterMCPAgentGate(func(owner, id string) bool { return owner == "owner-a" && id == "switched-on" })

	var none *AccountToken
	if none.AgentGrant() != nil {
		t.Error("no key granted something")
	}
	scoped := (&AccountToken{Owner: "owner-a", Scope: &TokenScope{Targets: []string{"agent:listed"}}}).AgentGrant()
	if !scoped("agent:listed") || scoped("agent:switched-on") {
		t.Error("a scoped key's grant is not exactly its list: the old switch must neither add nor take away")
	}
	old := (&AccountToken{Owner: "owner-a"}).AgentGrant()
	if !old("agent:switched-on") || old("agent:listed") || old("channel:switched-on") {
		t.Error("a key from before scoping must reach what the old switch says, and only agents")
	}
}

// A key's owner is told a week before it stops working, once per deadline,
// and again when it has stopped. A key pasted into a client used to just
// stop, and the first sign was the client failing.
func TestAKeysOwnerIsWarnedBeforeItStopsAndToldWhenItHas(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 90)
	soon := MintAccountTokenExpiring("dale", "Claude Desktop", &TokenScope{}, 3*24*time.Hour)
	MintAccountTokenExpiring("dale", "later", &TokenScope{}, 30*24*time.Hour)
	titles := func() map[string]int {
		out := map[string]int{}
		for _, n := range notices.List(RootDB, "dale") {
			out[n.Title] = n.Count
		}
		return out
	}

	SweepExpiredAccountTokens()
	SweepExpiredAccountTokens()
	got := titles()
	if got[`Your API key "Claude Desktop" stops working soon`] != 1 {
		t.Errorf("the key due in 3 days should be warned about once: %v", got)
	}
	if len(got) != 1 {
		t.Errorf("only the key due within a week should be warned about: %v", got)
	}
	if storedToken(soon).Warned == "" {
		t.Error("the warning was not remembered on the key")
	}

	// A new deadline is a new thing to be told about.
	if err := (AccountToken{Owner: "dale", ID: soon.ID}.Shorten(time.Now().Add(24 * time.Hour))); err != nil {
		t.Fatal(err)
	}
	SweepExpiredAccountTokens()
	if got := titles(); got[`Your API key "Claude Desktop" stops working soon`] != 2 {
		t.Errorf("a shortened key's new deadline was not warned about: %v", got)
	}

	// Past its deadline it is removed, on use or on the sweep, and that is said.
	stored := storedToken(soon)
	stored.Expires = time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
	RootDB.Set(accountTokenTable, accountTokenKey(soon.Token), stored)
	if _, ok := lookupAccountTokenOwner(soon.Token); ok {
		t.Fatal("an expired key still authenticates")
	}
	if got := titles(); got[`Your API key "Claude Desktop" stopped working`] != 1 {
		t.Errorf("the owner was not told the key stopped: %v", got)
	}
}

// A key names its record without its secret only while it still holds the
// secret: just minted. Read back from the store, it has none to give.
func TestOnlyAJustMintedKeyHasAStoreRef(t *testing.T) {
	prev := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = prev })
	k := MintAccountToken("u", "client")
	ref := k.StoreRef()
	var rec AccountToken
	if ref == "" || !RootDB.Get(accountTokenTable, ref, &rec) || rec.ID != k.ID {
		t.Fatalf("a just-minted key's ref %q does not find it: %+v", ref, rec)
	}
	back, _, ok := loadAccountToken(k.Token)
	if !ok || back.StoreRef() != "" {
		t.Errorf("a key read back from the store gave a ref: %q", back.StoreRef())
	}
	if (AccountToken{}).StoreRef() != "" || (AccountToken{Token: "not-a-key"}).StoreRef() != "" {
		t.Error("something that is not a key gave a ref")
	}
}

// setDeadline moves tok's stored deadline to d from now, as time passing would.
func setDeadline(t *testing.T, tok AccountToken, d time.Duration) {
	t.Helper()
	stored := storedToken(tok)
	stored.Expires = time.Now().UTC().Add(d).Format(time.RFC3339)
	RootDB.Set(accountTokenTable, accountTokenKey(tok.Token), stored)
}

// A key a sign-in made renews while its client uses it: each Renew moves its
// end out to its span again, within the admin's longest, and never closer. A
// pasted key's end stays where it was chosen, a shortened one's too, and one
// past its end is not brought back.
func TestASignInKeyRenewsWhileUsed(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 90)
	signedIn := MintAccountTokenExpiring("dale", "Claude (signed in)", &TokenScope{}, 30*24*time.Hour)
	if err := signedIn.KeepAlive(30); err != nil {
		t.Fatal(err)
	}
	pasted := MintAccountTokenExpiring("dale", "script", &TokenScope{}, 30*24*time.Hour)

	// Twenty-eight days on, each is two days from its end; then the client
	// renews.
	setDeadline(t, signedIn, 2*24*time.Hour)
	setDeadline(t, pasted, 2*24*time.Hour)
	ends, ok := signedIn.Renew()
	if !ok || daysLeft(t, storedToken(signedIn)) != 30 || int(time.Until(ends).Hours()/24+0.5) != 30 {
		t.Errorf("a used sign-in key was not renewed to 30 days: %v %d", ok, daysLeft(t, storedToken(signedIn)))
	}
	if ends, ok := pasted.Renew(); !ok || daysLeft(t, storedToken(pasted)) != 2 || int(time.Until(ends).Hours()/24+0.5) != 2 {
		t.Errorf("a pasted key's end moved: %v %d", ok, daysLeft(t, storedToken(pasted)))
	}
	if _, ok := (AccountToken{Owner: "someone-else", ID: signedIn.ID}).Renew(); ok {
		t.Error("another person's name renewed the key")
	}

	// Within the admin's longest, however long it was chosen for.
	keyLifetime(t, 10)
	setDeadline(t, signedIn, 2*24*time.Hour)
	signedIn.Renew()
	if d := daysLeft(t, storedToken(signedIn)); d != 10 {
		t.Errorf("renewed past the admin's longest: %d days", d)
	}
	// Never closer: a renewal shorter than what is left leaves it.
	setDeadline(t, signedIn, 20*24*time.Hour)
	signedIn.Renew()
	if d := daysLeft(t, storedToken(signedIn)); d != 20 {
		t.Errorf("a renewal brought the end closer: %d days", d)
	}
	keyLifetime(t, 90)

	// Shortened by its owner, it stays where they put it.
	if err := (AccountToken{Owner: "dale", ID: signedIn.ID}.Shorten(time.Now().Add(24 * time.Hour))); err != nil {
		t.Fatal(err)
	}
	signedIn.Renew()
	if d := daysLeft(t, storedToken(signedIn)); d != 1 || storedToken(signedIn).RenewDays != 0 {
		t.Errorf("a shortened key renewed: %d days, renew %d", d, storedToken(signedIn).RenewDays)
	}

	// Past its end it is gone, not renewed.
	lapsed := MintAccountTokenExpiring("dale", "idle client", &TokenScope{}, 30*24*time.Hour)
	_ = lapsed.KeepAlive(30)
	setDeadline(t, lapsed, -time.Minute)
	if _, ok := lapsed.Renew(); ok {
		t.Error("a key past its end was renewed")
	}

	// A key with no end has nothing to renew, and is not marked.
	keyLifetime(t, 0)
	forever := MintAccountTokenExpiring("dale", "forever", &TokenScope{}, 0)
	if err := forever.KeepAlive(30); err != nil || storedToken(forever).RenewDays != 0 || storedToken(forever).Expires != "" {
		t.Errorf("a key with no end was given one: %v %+v", err, storedToken(forever))
	}
	if ends, ok := forever.Renew(); !ok || !ends.IsZero() {
		t.Errorf("a key with no end: %v %v", ends, ok)
	}
}

// A renewing key is not warned about a week ahead (it ends only by going
// unused, and signing in again is the whole remedy), and when it does end
// its owner is told the client will ask them to sign in, not to make a key.
func TestARenewingKeyIsToldAboutAsOneThatLapses(t *testing.T) {
	acctFixture(t)
	keyLifetime(t, 90)
	signedIn := MintAccountTokenExpiring("dale", "Claude", &TokenScope{}, 30*24*time.Hour)
	_ = signedIn.KeepAlive(30)
	setDeadline(t, signedIn, 3*24*time.Hour)
	SweepExpiredAccountTokens()
	if list := notices.List(RootDB, "dale"); len(list) != 0 {
		t.Errorf("a renewing key was warned about: %v", list[0].Title)
	}
	setDeadline(t, signedIn, -time.Minute)
	SweepExpiredAccountTokens()
	list := notices.List(RootDB, "dale")
	if len(list) != 1 || !strings.Contains(list[0].Body, "30 days without using it") || !strings.Contains(list[0].Body, "sign in to gohort again") {
		t.Errorf("the lapse notice: %+v", list)
	}
}
