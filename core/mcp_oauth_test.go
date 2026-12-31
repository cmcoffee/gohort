package core

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestMCPPKCE(t *testing.T) {
	v, c := mcpPKCE()
	if v == "" || c == "" {
		t.Fatal("empty verifier or challenge")
	}
	sum := sha256.Sum256([]byte(v))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if c != want {
		t.Fatalf("challenge %q != S256(verifier) %q", c, want)
	}
	if s1, s2 := mcpRandomState(), mcpRandomState(); s1 == "" || s1 == s2 {
		t.Fatalf("state should be non-empty and vary: %q %q", s1, s2)
	}
}

func TestParseResourceMetadata(t *testing.T) {
	cases := map[string]string{
		`Bearer resource_metadata="https://rs.example/.well-known/oauth-protected-resource", error="x"`: "https://rs.example/.well-known/oauth-protected-resource",
		`Bearer resource_metadata=https://rs.example/prm`:                                               "https://rs.example/prm",
		`Bearer realm="x"`: "",
		``:                 "",
	}
	for header, want := range cases {
		if got := parseResourceMetadata(header); got != want {
			t.Errorf("parseResourceMetadata(%q) = %q, want %q", header, got, want)
		}
	}
}

func TestMCPCanonicalResource(t *testing.T) {
	cases := map[string]string{
		"https://mcp.atlassian.com/v1/mcp":  "https://mcp.atlassian.com/v1/mcp",
		"https://mcp.example.com/":          "https://mcp.example.com",
		"https://mcp.example.com/mcp?x=1#f": "https://mcp.example.com/mcp",
	}
	for in, want := range cases {
		if got := mcpCanonicalResource(in); got != want {
			t.Errorf("mcpCanonicalResource(%q) = %q, want %q", in, got, want)
		}
	}
}

// newStubAS returns an authorization server serving RFC 8414 metadata,
// DCR, and a token endpoint that distinguishes the two grant types.
func newStubAS(t *testing.T) *httptest.Server {
	t.Helper()
	standInsOnLoopback(t)
	mux := http.NewServeMux()
	var base string
	srv := httptest.NewServer(mux)
	base = srv.URL
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 base,
			"authorization_endpoint": base + "/authorize",
			"token_endpoint":         base + "/token",
			"registration_endpoint":  base + "/register",
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"client_id": "client-xyz"})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code_verifier") == "" || r.Form.Get("resource") == "" {
				w.WriteHeader(400)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "acc-1", "refresh_token": "ref-1", "expires_in": 3600,
			})
		case "refresh_token":
			// rotation-less refresh: no new refresh_token in the body.
			json.NewEncoder(w).Encode(map[string]any{
				"access_token": "acc-2", "expires_in": 3600,
			})
		default:
			w.WriteHeader(400)
		}
	})
	return srv
}

func TestMCPDiscover(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()

	rsMux := http.NewServeMux()
	rs := httptest.NewServer(rsMux)
	defer rs.Close()
	rsMux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"resource":              rs.URL + "/mcp",
			"authorization_servers": []string{as.URL},
		})
	})
	rsMux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+rs.URL+`/.well-known/oauth-protected-resource"`)
		w.WriteHeader(http.StatusUnauthorized)
	})

	cfg, err := mcpDiscover(context.Background(), rs.URL+"/mcp")
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	if cfg.AuthEndpoint != as.URL+"/authorize" || cfg.TokenEndpoint != as.URL+"/token" || cfg.RegistrationEndpoint != as.URL+"/register" {
		t.Fatalf("endpoints wrong: %+v", cfg)
	}
	if cfg.Resource != rs.URL+"/mcp" {
		t.Fatalf("resource = %q, want %q", cfg.Resource, rs.URL+"/mcp")
	}
}

func TestMCPWellKnownPRM(t *testing.T) {
	// Path-aware (RFC 9728): well-known segment inserted before the path.
	if got := mcpWellKnownPRM("https://mcp.example.com/v1/mcp"); got != "https://mcp.example.com/.well-known/oauth-protected-resource/v1/mcp" {
		t.Errorf("path-aware = %q", got)
	}
	// Root variant ignores the path.
	if got := mcpWellKnownPRMRoot("https://mcp.example.com/v1/mcp"); got != "https://mcp.example.com/.well-known/oauth-protected-resource" {
		t.Errorf("root = %q", got)
	}
	// No path: both forms collapse to the same origin URL.
	if got := mcpWellKnownPRM("https://mcp.example.com"); got != "https://mcp.example.com/.well-known/oauth-protected-resource" {
		t.Errorf("no-path = %q", got)
	}
}

func TestMCPApplyResourceParam(t *testing.T) {
	// Audience set → send audience, drop resource (Auth0/Atlassian style).
	aud := url.Values{}
	mcpApplyResourceParam(aud, mcpOAuthConfig{Resource: "https://mcp.x/v1", Audience: "api.atlassian.com"})
	if aud.Get("audience") != "api.atlassian.com" || aud.Get("resource") != "" {
		t.Errorf("audience mode: %v", aud)
	}
	// No audience → send the RFC 8707 resource indicator (the MCP default).
	res := url.Values{}
	mcpApplyResourceParam(res, mcpOAuthConfig{Resource: "https://mcp.x/v1"})
	if res.Get("resource") != "https://mcp.x/v1" || res.Get("audience") != "" {
		t.Errorf("resource mode: %v", res)
	}
}

func TestMCPRegisterClient(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()
	id, _, err := mcpRegisterClient(context.Background(), as.URL+"/register", "https://gohort.local/cb")
	if err != nil {
		t.Fatalf("register: %v", err)
	}
	if id != "client-xyz" {
		t.Fatalf("client_id = %q", id)
	}
}

func TestMCPExchangeAndRefresh(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()
	cfg := mcpOAuthConfig{ClientID: "client-xyz", TokenEndpoint: as.URL + "/token", Resource: "https://mcp.example/mcp"}

	tok, err := mcpExchangeCode(context.Background(), cfg, "the-code", "the-verifier", "https://gohort.local/cb")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if tok.AccessToken != "acc-1" || tok.RefreshToken != "ref-1" {
		t.Fatalf("token = %+v", tok)
	}
	if tok.Expiry.IsZero() {
		t.Fatal("expiry not set")
	}

	refreshed, err := mcpRefreshAccess(context.Background(), cfg, tok)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if refreshed.AccessToken != "acc-2" {
		t.Fatalf("refreshed access = %q", refreshed.AccessToken)
	}
	if refreshed.RefreshToken != "ref-1" { // carried forward (no rotation in stub)
		t.Fatalf("refresh token should carry forward, got %q", refreshed.RefreshToken)
	}
}

func TestMCPExchangeRequiresPKCEAndResource(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()
	cfg := mcpOAuthConfig{ClientID: "client-xyz", TokenEndpoint: as.URL + "/token", Resource: ""}
	// Empty resource -> stub returns 400.
	if _, err := mcpExchangeCode(context.Background(), cfg, "c", "v", "https://gohort.local/cb"); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected 400 for missing resource, got %v", err)
	}
}

// A Dynamic Client Registration client is registered ONCE and cached,
// with whichever callback the first flow happened to use. The second
// entry point then sends a URI that client never registered, and the
// AUTHORIZATION SERVER refuses it — on its own page, where nothing here
// can see the error and nothing can be registered by hand, because the
// client was created programmatically.
//
// Reported as: an Atlassian connector that worked from the admin page
// answered "the app's callback URL is invalid" on Reconnect.
func TestClientRegistrationCoversEveryCallbackThisDeploymentSends(t *testing.T) {
	const base = "https://gohort.example.com"
	got := MCPRedirectURIs(base + "/account/mcp/callback")
	if len(got) != 2 {
		t.Fatalf("both callbacks should be registered, got %v", got)
	}
	// The one that started the flow stays first: it is the redirect_uri
	// actually sent, and some servers treat the first as the default.
	if got[0] != base+"/account/mcp/callback" {
		t.Errorf("the active URI should lead: %v", got)
	}
	if got[1] != base+"/admin/api/mcp-servers/oauth/callback" {
		t.Errorf("the sibling path is wrong: %v", got)
	}
	// Symmetrically from the admin side.
	if from := MCPRedirectURIs(base + "/admin/api/mcp-servers/oauth/callback"); len(from) != 2 ||
		from[0] != base+"/admin/api/mcp-servers/oauth/callback" {
		t.Errorf("derived from the admin callback: %v", from)
	}
	// The base is PRESERVED, never rebuilt — a redirect URI that differs
	// by one character is not the same URI.
	if odd := MCPRedirectURIs("https://host:8443/sub/account/mcp/callback"); odd[1] != "https://host:8443/sub/admin/api/mcp-servers/oauth/callback" {
		t.Errorf("a non-root base should survive: %v", odd)
	}
	// An unrecognised callback is registered alone rather than having a
	// sibling invented for it.
	if lone := MCPRedirectURIs("https://x/custom/cb"); len(lone) != 1 {
		t.Errorf("nothing should be guessed: %v", lone)
	}

	// And the cached client remembers what it holds, so a flow can tell
	// whether the URI it is about to send will be refused.
	c := mcpOAuthConfig{RegisteredRedirects: got}
	if !c.knowsRedirect(base + "/admin/api/mcp-servers/oauth/callback") {
		t.Error("a registered URI should be recognised")
	}
	if c.knowsRedirect(base + "/somewhere/else") {
		t.Error("an unregistered URI must not read as registered")
	}
	// A client from before the field was recorded knows nothing, which is
	// what triggers the re-registration rather than a silent failure.
	old := mcpOAuthConfig{ClientID: "abc"}
	if old.knowsRedirect(base + "/account/mcp/callback") {
		t.Error("an unrecorded client should not claim to hold a URI")
	}
}

// The authorization endpoint is where a person's browser is sent, and the
// server names it: one that is not a web address is refused at discovery.
func TestMCPDiscoverRefusesAnEndpointThatIsNotAWebAddress(t *testing.T) {
	asMux := http.NewServeMux()
	as := httptest.NewServer(asMux)
	defer as.Close()
	asMux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": "javascript:alert(document.cookie)",
			"token_endpoint":         as.URL + "/token",
		})
	})
	rsMux := http.NewServeMux()
	rs := httptest.NewServer(rsMux)
	defer rs.Close()
	rsMux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": rs.URL + "/mcp", "authorization_servers": []string{as.URL}})
	})
	rsMux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+rs.URL+`/.well-known/oauth-protected-resource"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	if cfg, err := mcpDiscover(context.Background(), rs.URL+"/mcp"); err == nil {
		t.Fatalf("a javascript: authorization endpoint was taken: %+v", cfg)
	}
}

// The signed-in name on the dashboard is text, not markup.
func TestTheDashboardEscapesTheSignedInName(t *testing.T) {
	if out := dashboardAuthBar(`<img src=x onerror=alert(1)>`); strings.Contains(out, "<img") {
		t.Errorf("the name went into the page as markup: %s", out)
	}
}

// The admin test of a per-user OAuth server checks the sign-in setup instead of
// attempting a handshake that, with no one signed in, can only answer 401.
func TestMCPTestOAuthChecksSignInNotHandshake(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()
	noReg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": "https://idp.example/authorize",
			"token_endpoint":         "https://idp.example/token",
		})
	}))
	defer noReg.Close()

	server := func(asURL string) *httptest.Server {
		mux := http.NewServeMux()
		rs := httptest.NewServer(mux)
		mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
			json.NewEncoder(w).Encode(map[string]any{"resource": rs.URL + "/mcp", "authorization_servers": []string{asURL}})
		})
		mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		})
		return rs
	}
	m := &MCPManager{}

	rs := server(as.URL)
	defer rs.Close()
	msg, err := m.TestOAuthSignIn(context.Background(), MCPServerConfig{Name: "x", URL: rs.URL + "/mcp", AuthMode: MCPAuthOAuth})
	if err != nil || !strings.Contains(msg, "registers gohort itself") {
		t.Fatalf("auto-registering provider: msg=%q err=%v", msg, err)
	}

	rs2 := server(noReg.URL)
	defer rs2.Close()
	if _, err := m.TestOAuthSignIn(context.Background(), MCPServerConfig{Name: "x", URL: rs2.URL + "/mcp", AuthMode: MCPAuthOAuth}); err == nil || !strings.Contains(err.Error(), "Client ID") {
		t.Fatalf("provider without registration should ask for a Client ID, got %v", err)
	}
	msg, err = m.TestOAuthSignIn(context.Background(), MCPServerConfig{Name: "x", URL: rs2.URL + "/mcp", AuthMode: MCPAuthOAuth, OAuthClientID: "mine"})
	if err != nil || !strings.Contains(msg, "Client ID given here") {
		t.Fatalf("manual client: msg=%q err=%v", msg, err)
	}
}

// The name an MCP server shows for this deployment (its consent page, its
// list of connected apps) is the Service name, and Gohort when that is unset.
func TestTheNameAnMCPServerShowsIsTheServiceName(t *testing.T) {
	var got []string
	standInsOnLoopback(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientName string `json:"client_name"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body.ClientName)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"client_id":"c-1"}`))
	}))
	defer srv.Close()
	prev := ServiceNameFunc
	defer func() { ServiceNameFunc = prev }()
	for _, name := range []string{"", "Team Desk"} {
		ServiceNameFunc = func() string { return name }
		if _, _, err := mcpRegisterClient(context.Background(), srv.URL+"/register", "https://gohort.local/cb"); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(got, "|") != "Gohort|Team Desk" {
		t.Errorf("registered as %q", got)
	}
}

// standInsOnLoopback lets a test's stand-in servers, which listen on
// loopback, be reached by OAuth calls for a server that is not an
// administrator's, which refuse the machine gohort runs on: they stand for a
// server on this network. TestOAuthForSomebodysOwnServerRefusesThisMachine
// is the refusal itself.
func standInsOnLoopback(t *testing.T) {
	t.Helper()
	prev := mcpOAuthRecordHTTP
	mcpOAuthRecordHTTP = mcpOAuthHTTP
	t.Cleanup(func() { mcpOAuthRecordHTTP = prev })
}

// OAuth calls for somebody's own server refuse the machine gohort runs on: a
// public server's metadata could name a token endpoint on loopback, and a
// refresh would post there with nobody watching. An administrator's server
// (named as theirs are) reaches it; somebody's own server, for a person who
// is not an administrator, does not.
func TestOAuthForSomebodysOwnServerRefusesThisMachine(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()
	var out map[string]any
	own := mcpOAuthContext(context.Background(), "personal:alice/x", "alice")
	if err := mcpGetJSON(own, srv.URL, &out); err == nil || !strings.Contains(err.Error(), "machine gohort runs on") {
		t.Errorf("alice's own server's OAuth reached the machine gohort runs on: %v", err)
	}
	if err := mcpGetJSON(context.Background(), srv.URL, &out); err == nil {
		t.Error("an unmarked OAuth call reached the machine gohort runs on")
	}
	admins := mcpOAuthContext(context.Background(), "github", "alice")
	if err := mcpGetJSON(admins, srv.URL, &out); err != nil {
		t.Errorf("an administrator's server's OAuth on this machine: %v", err)
	}
}
