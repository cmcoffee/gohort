package core

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/cmcoffee/snugforge/kvlite"
)

// A person's own MCP server signs in with one of their credentials as a
// dispatch would: their own name resolves, its key goes only where its
// allow-list says, and a credential that cannot make the POST every MCP
// request is (or asks before it) is refused rather than half used.
func TestAuthorizeRequestAsHoldsToTheCredential(t *testing.T) {
	s := reachFixture(t)
	if err := s.Save(SecureCredential{Name: "tracker", Type: SecureCredBearer, BaseURL: "https://mcp.example.com", Owner: "root"}, "k-123"); err != nil {
		t.Fatal(err)
	}
	sign := func(user, cred, u string) (string, error) {
		req, _ := http.NewRequest(http.MethodPost, u, nil)
		err := s.AuthorizeRequestAs(user, cred, req)
		return req.Header.Get("Authorization"), err
	}
	if got, err := sign("root", "tracker", "https://mcp.example.com/mcp"); err != nil || got != "Bearer k-123" {
		t.Fatalf("the owner's request was not signed: %q %v", got, err)
	}
	if got, err := sign("root", "tracker", "https://elsewhere.example.com/mcp"); err == nil || got != "" {
		t.Errorf("the key went outside the credential's allow-list: %q %v", got, err)
	}
	if got, err := sign("alice", "tracker", "https://mcp.example.com/mcp"); err == nil || got != "" {
		t.Errorf("someone else's own credential signed alice's request: %q %v", got, err)
	}
	if err := s.mutateOwned("root", "tracker", func(c *SecureCredential) { c.ConfirmWrites = true }); err != nil {
		t.Fatal(err)
	}
	if got, err := sign("root", "tracker", "https://mcp.example.com/mcp"); err == nil || got != "" || !strings.Contains(err.Error(), "asks before writes") {
		t.Errorf("a credential that asks before writes signed an MCP POST: %q %v", got, err)
	}
	// The deployment's ask before writes does not reach MCP servers: every
	// MCP request is a POST, reads included, so it would turn every server off.
	if err := s.mutateOwned("root", "tracker", func(c *SecureCredential) { c.ConfirmWrites = false }); err != nil {
		t.Fatal(err)
	}
	AuthDB().Set(WebTable, askBeforeAPIWritesKey, "on")
	if got, err := sign("root", "tracker", "https://mcp.example.com/mcp"); err != nil || got != "Bearer k-123" {
		t.Errorf("the deployment's ask before writes turned off an MCP server's key: %q %v", got, err)
	}
	AuthDB().Set(WebTable, askBeforeAPIWritesKey, "off")
	if err := s.mutateOwned("root", "tracker", func(c *SecureCredential) { c.ConfirmWrites, c.AllowedMethods = false, []string{"GET"} }); err != nil {
		t.Fatal(err)
	}
	if _, err := sign("root", "tracker", "https://mcp.example.com/mcp"); err == nil || !strings.Contains(err.Error(), "POST") {
		t.Errorf("a credential limited to GET signed an MCP POST: %v", err)
	}
}

// An MCP server's OAuth calls reach this network, as its tool calls do, and
// never a cloud metadata address: the endpoints come from the server's own
// metadata, so whoever runs it names them, and a refresh calls them again
// with nobody watching. The refused dial fails before it connects.
func TestMCPOAuthReachesThisNetworkButNeverTheMetadataAddress(t *testing.T) {
	as := newStubAS(t)
	defer as.Close()
	rsMux := http.NewServeMux()
	rs := httptest.NewServer(rsMux)
	defer rs.Close()
	rsMux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": rs.URL + "/mcp", "authorization_servers": []string{as.URL}})
	})
	// A server whose metadata sends sign-in to the metadata address.
	const metadataAS = "http://169.254.169.254"
	badMux := http.NewServeMux()
	bad := httptest.NewServer(badMux)
	defer bad.Close()
	badMux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": bad.URL + "/mcp", "authorization_servers": []string{metadataAS}})
	})
	// Refused before it connects; the deadline only bounds a build where it
	// is not.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	m := &MCPManager{db: &DBase{Store: kvlite.MemStore()}, oauthPending: map[string]mcpPendingAuth{}}
	st := MCPOAuthStart{User: "alice", Server: "personal:alice/x", URL: rs.URL + "/mcp", RedirectURI: "https://gohort.example.com/account/mcp/callback"}
	u, err := m.StartOAuthFor(st)
	if err != nil || !strings.HasPrefix(u, as.URL+"/authorize") {
		t.Fatalf("a server on this network should sign in: %q %v", u, err)
	}
	if _, err := mcpRefreshAccess(ctx, mcpOAuthConfig{TokenEndpoint: as.URL + "/token", ClientID: "c"}, mcpOAuthToken{RefreshToken: "r"}); err != nil {
		t.Errorf("a refresh on this network: %v", err)
	}
	if _, err := mcpRefreshAccess(ctx, mcpOAuthConfig{TokenEndpoint: metadataAS + "/token", ClientID: "c"}, mcpOAuthToken{RefreshToken: "r"}); err == nil || !strings.Contains(err.Error(), "cloud metadata") {
		t.Errorf("a refresh to the metadata address: %v", err)
	}
	if _, err := mcpExchangeCode(ctx, mcpOAuthConfig{TokenEndpoint: metadataAS + "/token", ClientID: "c"}, "code", "v", st.RedirectURI); err == nil || !strings.Contains(err.Error(), "cloud metadata") {
		t.Errorf("a code exchange at the metadata address: %v", err)
	}
	if _, err := m.StartOAuthFor(MCPOAuthStart{User: "alice", Server: "personal:alice/bad", URL: bad.URL + "/mcp", RedirectURI: st.RedirectURI}); err == nil {
		t.Error("sign-in went ahead with the metadata address as its authorization server")
	}
	if _, ok := m.loadOAuthCfg("personal:alice/bad"); ok {
		t.Error("a client was registered at the metadata address")
	}
	// And no administrator's server name can be taken for one.
	if _, err := m.StartOAuthFor(MCPOAuthStart{User: "alice", Server: "jira", URL: rs.URL + "/mcp", RedirectURI: st.RedirectURI}); err == nil {
		t.Error("a personal sign-in was started under an administrator's server name")
	}
}

// The provider shows the name a client was registered under, and a sign-in
// never updates it. A server registers again on a sign-in once the Service
// name has changed, unless someone else's sign-in rests on its client: a
// person's own server always, an administrator's once nobody else is in.
func TestAnOAuthClientTakesANewServiceName(t *testing.T) {
	var names []string
	standInsOnLoopback(t)
	mux := http.NewServeMux()
	as := httptest.NewServer(mux)
	defer as.Close()
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"issuer": as.URL, "authorization_endpoint": as.URL + "/authorize",
			"token_endpoint": as.URL + "/token", "registration_endpoint": as.URL + "/register"})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ClientName string `json:"client_name"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		names = append(names, body.ClientName)
		json.NewEncoder(w).Encode(map[string]any{"client_id": "client-" + body.ClientName})
	})
	rsMux := http.NewServeMux()
	rs := httptest.NewServer(rsMux)
	defer rs.Close()
	rsMux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": rs.URL + "/mcp", "authorization_servers": []string{as.URL}})
	})
	prev := ServiceNameFunc
	defer func() { ServiceNameFunc = prev }()
	service := "gohort"
	ServiceNameFunc = func() string { return service }

	m := &MCPManager{db: &DBase{Store: kvlite.MemStore()}, oauthPending: map[string]mcpPendingAuth{}}
	st := MCPOAuthStart{User: "alice", Server: "personal:alice/x", URL: rs.URL + "/mcp", RedirectURI: "https://gohort.example.com/account/mcp/callback"}
	start := func() string {
		t.Helper()
		if _, err := m.StartOAuthFor(st); err != nil {
			t.Fatal(err)
		}
		oc, _ := m.loadOAuthCfg(st.Server)
		return oc.ClientID
	}
	if id := start(); id != "client-gohort" {
		t.Fatalf("first sign-in registered %q", id)
	}
	if start(); len(names) != 1 {
		t.Errorf("a sign-in under the same name registered again: %v", names)
	}
	service = "Gohort"
	if id := start(); id != "client-Gohort" {
		t.Errorf("after the rename the client is still %q (registered %v)", id, names)
	}
	if start(); len(names) != 2 {
		t.Errorf("registered again with no change of name: %v", names)
	}
	// One registered before the name was remembered takes it on its next sign-in.
	oc, _ := m.loadOAuthCfg(st.Server)
	oc.RegisteredName = ""
	m.saveOAuthCfg(st.Server, oc)
	if start(); len(names) != 3 {
		t.Errorf("a client with no remembered name kept it: %v", names)
	}

	// An administrator's server keeps its client while anyone else is signed
	// in to it, and takes the new name once nobody is. Alice is an
	// administrator: with no External URL, only one registers it first.
	auth := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(auth, "alice", "pw", true)
	prevAuth := AuthDB
	AuthDB = func() Database { return auth }
	defer func() { AuthDB = prevAuth }()
	admin := MCPServerConfig{Name: "tracker", URL: rs.URL + "/mcp", AuthMode: MCPAuthOAuth}
	if _, err := m.startOAuth(admin, MCPOAuthStart{User: "alice", RedirectURI: st.RedirectURI}); err != nil {
		t.Fatal(err)
	}
	m.saveOAuthToken("tracker", "alice", mcpOAuthToken{AccessToken: "a", RefreshToken: "r"})
	service = "Team Desk"
	if _, err := m.startOAuth(admin, MCPOAuthStart{User: "bob", RedirectURI: st.RedirectURI}); err != nil {
		t.Fatal(err)
	}
	if aoc, _ := m.loadOAuthCfg("tracker"); aoc.ClientID != "client-Gohort" || len(names) != 4 {
		t.Errorf("an administrator's client was registered again under someone else's sign-in: %q %v", aoc.ClientID, names)
	}
	// Alice's own sign-in does not hold it back from her.
	if _, err := m.startOAuth(admin, MCPOAuthStart{User: "alice", RedirectURI: st.RedirectURI}); err != nil {
		t.Fatal(err)
	}
	if aoc, _ := m.loadOAuthCfg("tracker"); aoc.ClientID != "client-Team Desk" || len(names) != 5 {
		t.Errorf("the only one signed in reconnected and the client kept its name: %q %v", aoc.ClientID, names)
	}
}
