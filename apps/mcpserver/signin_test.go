package mcpserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/oauthsrv"
	"github.com/cmcoffee/snugforge/kvlite"
)

// With OAuth sign-in on, a client that brings nothing is sent to sign in with
// a 401 naming the sign-in, at either address, the handshake included: that
// answer is what starts its sign-in. Pasted keys, right or wrong, sessions
// and the status page keep the answers they had, and so does everything
// while the switch is off.
func TestAClientWithNothingIsSentToSignIn(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "user-a", "pw-a-123", false)
	AuthDB = func() Database { return db }
	RootDB = db
	SetTunablesDB(db)
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot; SetTunablesDB(nil) })
	db.Set(WebTable, "external_url", "https://gohort.example")
	key := MintAccountTokenScoped("user-a", "client", &TokenScope{Features: KeyKindDoors(KeyKindMCP)})

	app := &MCPServer{}
	app.DB = db.Bucket("mcpserver")
	call := func(path string, set func(*http.Request)) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		r.Header.Set("Content-Type", "application/json")
		if set != nil {
			set(r)
		}
		w := httptest.NewRecorder()
		if strings.HasPrefix(path, "/mcp/app/") {
			app.handleApp(w, r)
		} else {
			app.handle(w, r)
		}
		return w
	}

	// Off: the open handshake answers everyone, as it always has.
	if w := call("/mcp/", nil); w.Code != http.StatusOK {
		t.Fatalf("switch off, no credential: %d %s", w.Code, w.Body.String())
	}

	db.Set(WebTable, oauthsrv.SwitchKey, 1.0)
	InvalidateTunables()
	for path, meta := range map[string]string{
		"/mcp/":        "https://gohort.example/.well-known/oauth-protected-resource/mcp",
		"/mcp/app/wx/": "https://gohort.example/.well-known/oauth-protected-resource/mcp/app/wx",
	} {
		w := call(path, nil)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), `resource_metadata="`+meta+`"`) {
			t.Errorf("%s with nothing: %d %q", path, w.Code, w.Header().Get("WWW-Authenticate"))
		}
	}
	if w := call("/mcp/", func(r *http.Request) { r.Header.Set("Authorization", "Bearer not-a-token") }); w.Code != http.StatusUnauthorized {
		t.Errorf("a bearer token that resolves to nobody: %d, want 401 so the client signs in again", w.Code)
	}
	for name, set := range map[string]func(*http.Request){
		"a wrong pasted key":       func(r *http.Request) { r.Header.Set("X-API-Key", "ght_wrong") },
		"a right key as X-API-Key": func(r *http.Request) { r.Header.Set("X-API-Key", key.Token) },
		"a right key as Bearer":    func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key.Token) },
		"a session": func(r *http.Request) {
			r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "user-a")})
		},
	} {
		if w := call("/mcp/", set); w.Code != http.StatusOK {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
	}
	// A browser after the status page is not a client.
	r := httptest.NewRequest(http.MethodGet, "/mcp/", nil)
	r.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	app.handle(w, r)
	if w.Code == http.StatusUnauthorized && w.Header().Get("WWW-Authenticate") != "" {
		t.Error("the status page in a browser was answered with a sign-in challenge")
	}
}
