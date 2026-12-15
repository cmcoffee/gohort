package oauthsrv

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// site is a deployment with the switch and External URL given, for one test.
func site(t *testing.T, on bool, external string) {
	t.Helper()
	db := &DBase{Store: kvlite.MemStore()}
	prev, prevRoot, prevLimit := AuthDB, RootDB, registrations
	AuthDB = func() Database { return db }
	RootDB = db
	registrations = NewRateLimiter(20, time.Hour)
	SetTunablesDB(db)
	t.Cleanup(func() { AuthDB, RootDB, registrations = prev, prevRoot, prevLimit; SetTunablesDB(nil) })
	// Stored either way: the switch defaults on, so "off" must be set.
	if on {
		db.Set(WebTable, SwitchKey, 1.0)
	} else {
		db.Set(WebTable, SwitchKey, 0.0)
	}
	if external != "" {
		db.Set(WebTable, "external_url", external)
	}
	InvalidateTunables()
}

func get(h http.HandlerFunc, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

// The issuer is the External URL, and only one a client can trust: https, or
// http on this machine.
func TestTheIssuerIsATrustworthyExternalURL(t *testing.T) {
	for ext, want := range map[string]string{
		"":                            "",
		"https://gohort.example/":     "https://gohort.example",
		"https://gohort.example/base": "",
		"http://gohort.example":       "",
		"http://127.0.0.1:8181":       "http://127.0.0.1:8181",
		"http://localhost:8181/":      "http://localhost:8181",
		"https://gohort.example/?x=1": "",
		"gohort.example":              "",
	} {
		site(t, true, ext)
		if got := Issuer(); got != want {
			t.Errorf("External URL %q: issuer %q, want %q", ext, got, want)
		}
		if Enabled() != (want != "") {
			t.Errorf("External URL %q, switch on: enabled %v", ext, Enabled())
		}
	}
}

// Off, or on without a usable External URL, the deployment looks as it did:
// no metadata, and a challenge that names nothing.
func TestOffIsInvisible(t *testing.T) {
	for _, c := range []struct {
		on  bool
		ext string
	}{{false, "https://gohort.example"}, {true, ""}, {true, "http://gohort.example"}} {
		site(t, c.on, c.ext)
		if w := get(handleASMetadata, asMetadataPath); w.Code != http.StatusNotFound {
			t.Errorf("on=%v ext=%q: server metadata %d", c.on, c.ext, w.Code)
		}
		if w := get(handleResourceMetadata, prmPrefix+"mcp"); w.Code != http.StatusNotFound {
			t.Errorf("on=%v ext=%q: resource metadata %d", c.on, c.ext, w.Code)
		}
	}
	site(t, false, "")
	w := httptest.NewRecorder()
	Challenge(w, "/mcp", "sign in")
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != "" {
		t.Errorf("a challenge with no issuer: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
}

// On, the metadata names the endpoints under the External URL, PKCE S256 and
// public clients only.
func TestTheServerMetadata(t *testing.T) {
	site(t, true, "https://gohort.example")
	w := get(handleASMetadata, asMetadataPath)
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil || w.Code != http.StatusOK {
		t.Fatalf("metadata: %d %s", w.Code, w.Body.String())
	}
	want := map[string]string{
		"issuer":                 "https://gohort.example",
		"authorization_endpoint": "https://gohort.example/oauth/authorize",
		"token_endpoint":         "https://gohort.example/oauth/token",
		"registration_endpoint":  "https://gohort.example/oauth/register",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %s", k, m[k], v)
		}
	}
	for k, v := range map[string]string{
		"code_challenge_methods_supported":      `["S256"]`,
		"token_endpoint_auth_methods_supported": `["none"]`,
		"grant_types_supported":                 `["authorization_code","refresh_token"]`,
	} {
		if b, _ := json.Marshal(m[k]); string(b) != v {
			t.Errorf("%s = %s, want %s", k, b, v)
		}
	}
	if m["client_id_metadata_document_supported"] != true {
		t.Error("client metadata documents not offered")
	}
	if w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Error("a browser-based client cannot read the metadata")
	}
}

// Each MCP address has its own resource metadata, pointing at this issuer;
// nothing else under the prefix does.
func TestTheResourceMetadata(t *testing.T) {
	site(t, true, "https://gohort.example")
	for path, resource := range map[string]string{
		"mcp":         "https://gohort.example/mcp",
		"mcp/":        "https://gohort.example/mcp",
		"mcp/app/wx":  "https://gohort.example/mcp/app/wx",
		"mcp/app/wx/": "https://gohort.example/mcp/app/wx",
	} {
		w := get(handleResourceMetadata, prmPrefix+path)
		var m map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if m["resource"] != resource {
			t.Errorf("%s: resource %v, want %s", path, m["resource"], resource)
		}
		if b, _ := json.Marshal(m["authorization_servers"]); string(b) != `["https://gohort.example"]` {
			t.Errorf("%s: authorization servers %s", path, b)
		}
	}
	// The root form, which a client tries when it missed the 401's pointer,
	// describes the whole server.
	w := get(handleResourceMetadata, prmRoot)
	var root map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &root); err != nil || w.Code != http.StatusOK || root["resource"] != "https://gohort.example/mcp" {
		t.Errorf("the root metadata: %d %s", w.Code, w.Body.String())
	}
	for _, path := range []string{"", "admin", "mcp/app/", "mcp/app/wx/x", "mcpx"} {
		if w := get(handleResourceMetadata, prmPrefix+path); w.Code != http.StatusNotFound {
			t.Errorf("%q is not an MCP address but has metadata: %d", path, w.Code)
		}
	}
}

// A challenge names the resource's metadata, so a client can find the
// sign-in from the 401 alone.
func TestAChallengeNamesTheMetadata(t *testing.T) {
	site(t, true, "https://gohort.example")
	w := httptest.NewRecorder()
	Challenge(w, "/mcp/app/wx/", "sign in")
	want := `Bearer resource_metadata="https://gohort.example/.well-known/oauth-protected-resource/mcp/app/wx"`
	if w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") != want {
		t.Errorf("challenge: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
}

// A browser's preflight is answered without touching anything.
func TestAPreflightIsAnswered(t *testing.T) {
	site(t, true, "https://gohort.example")
	w := httptest.NewRecorder()
	handleASMetadata(w, httptest.NewRequest(http.MethodOptions, asMetadataPath, nil))
	if w.Code != http.StatusNoContent || !strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight: %d %v", w.Code, w.Header())
	}
}

// Sign-in is on by default: a deployment that never set the switch, with a
// usable External URL, offers it; one that turned it off does not.
func TestSignInIsOnUnlessTurnedOff(t *testing.T) {
	site(t, false, "https://gohort.example")
	if Enabled() {
		t.Fatal("switched off, still enabled")
	}
	RootDB.Unset(WebTable, SwitchKey)
	InvalidateTunables()
	if !Enabled() {
		t.Fatal("never set, with an https External URL: sign-in should be on")
	}
	if w := get(handleASMetadata, asMetadataPath); w.Code != http.StatusOK {
		t.Errorf("never set: server metadata %d", w.Code)
	}
}
