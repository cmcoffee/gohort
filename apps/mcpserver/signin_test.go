package mcpserver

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
	"time"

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

	// Off (set, since the switch defaults on): the open handshake answers
	// everyone, as it always has.
	db.Set(WebTable, oauthsrv.SwitchKey, 0.0)
	InvalidateTunables()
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

// A client that signs in end to end gets a token that opens this MCP
// server as the key it stands for, and not an app's address it was not
// issued for.
func TestAClientSignsInAndConnects(t *testing.T) {
	prevAuth, prevRoot := AuthDB, RootDB
	db := &DBase{Store: kvlite.MemStore()}
	AuthSetUser(db, "user-a", "pw-a-123", false)
	AuthDB = func() Database { return db }
	RootDB = db
	SetTunablesDB(db)
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot; SetTunablesDB(nil) })
	db.Set(WebTable, "external_url", "https://gohort.example")
	db.Set(WebTable, oauthsrv.SwitchKey, 1.0)
	InvalidateTunables()

	// Register.
	w := httptest.NewRecorder()
	oauthsrv.Register(w, httptest.NewRequest(http.MethodPost, "/oauth/register",
		strings.NewReader(`{"client_name":"Desk Assistant","redirect_uris":["http://127.0.0.1/callback"]}`)))
	var reg map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &reg)
	client, _ := reg["client_id"].(string)

	// Authorize, signed in, and approve as the consent page would.
	verifier := strings.Repeat("v", 50)
	sum := sha256.Sum256([]byte(verifier))
	p := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"http://127.0.0.1:40111/callback"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {"https://gohort.example/mcp"}}
	r := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+p.Encode(), nil)
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(db, "user-a")})
	w = httptest.NewRecorder()
	oauthsrv.Authorize(w, r)
	id := strings.TrimPrefix(w.Header().Get("Location"), oauthsrv.ConsentPath+"?req=")
	key := MintAccountTokenScoped("user-a", "Desk Assistant", &TokenScope{Features: KeyKindDoors(KeyKindMCP)})
	to, err := oauthsrv.Approve(id, "user-a", key)
	if err != nil {
		t.Fatalf("approve: %v (authorize said %d %q)", err, w.Code, w.Header().Get("Location"))
	}
	back, _ := url.Parse(to)

	// Exchange the code.
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "client_id": {client},
		"redirect_uri": {"http://127.0.0.1:40111/callback"}, "code_verifier": {verifier}}
	r = httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w = httptest.NewRecorder()
	oauthsrv.Token(w, r)
	var tok map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &tok)
	access, _ := tok["access_token"].(string)
	if access == "" {
		t.Fatalf("token: %d %s", w.Code, w.Body.String())
	}

	app := &MCPServer{}
	app.DB = db.Bucket("mcpserver")
	stream := func(path string) *httptest.ResponseRecorder {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
		defer cancel()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		r.Header.Set("Accept", "text/event-stream")
		r.Header.Set("Authorization", "Bearer "+access)
		w := httptest.NewRecorder()
		if strings.HasPrefix(path, "/mcp/app/") {
			app.handleApp(w, r)
		} else {
			app.handle(w, r)
		}
		return w
	}
	if w := stream("/mcp/"); w.Code != http.StatusOK {
		t.Errorf("the signed-in client on the server it signed in to: %d %s", w.Code, w.Body.String())
	}
	if w := stream("/mcp/app/wx/"); w.Code != http.StatusUnauthorized || w.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("the token at an app's address it was not issued for: %d %q", w.Code, w.Header().Get("WWW-Authenticate"))
	}
	// However it is sent, below an app's address too, and with sign-in
	// switched off since: it was asked of the Authorization header alone, at
	// two addresses, while sign-in was on.
	elsewhere := func(path string, set func(*http.Request)) int {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
		set(r)
		w := httptest.NewRecorder()
		app.handleApp(w, r)
		return w.Code
	}
	asKey := func(r *http.Request) { r.Header.Set("X-API-Key", access) }
	if code := elsewhere("/mcp/app/wx/", asKey); code != http.StatusUnauthorized {
		t.Errorf("the token sent as X-API-Key at an app's address it was not issued for: %d", code)
	}
	if code := elsewhere("/mcp/app/wx/tools/list", asKey); code != http.StatusUnauthorized {
		t.Errorf("the token below an app's address it was not issued for: %d", code)
	}
	db.Set(WebTable, oauthsrv.SwitchKey, 0.0)
	InvalidateTunables()
	if code := elsewhere("/mcp/app/wx/", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+access) }); code != http.StatusUnauthorized {
		t.Errorf("with sign-in switched off, the token at an address it was not issued for: %d", code)
	}
	// The gate every MCP address asks, on its own, with sign-in off.
	r = httptest.NewRequest(http.MethodPost, "/mcp/app/wx/", nil)
	r.Header.Set("Authorization", "Bearer "+access)
	if w := httptest.NewRecorder(); !signInFirst(w, r, "/mcp/app/wx") || w.Code != http.StatusUnauthorized {
		t.Errorf("with sign-in switched off, signInFirst let a token in at an address it was not issued for: %d", w.Code)
	}
	// And an app handler's address (app_handlers.go), which never asked.
	r = httptest.NewRequest(http.MethodPost, "/mcp/test-forge/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	r.Header.Set("Authorization", "Bearer "+access)
	w = httptest.NewRecorder()
	app.handleAppHandler(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("the token at an app handler's address it was not issued for: %d %s", w.Code, w.Body.String())
	}
	db.Set(WebTable, oauthsrv.SwitchKey, 1.0)
	InvalidateTunables()

	// The address without its slash, the resource the sign-in named, is the
	// server too, through the session layer: Claude's connectors post there,
	// and were refused before the server saw them. A browser is still sent to
	// the status page at "/mcp/".
	app.mountBare()
	mux := http.NewServeMux()
	mux.HandleFunc(bareAddress, app.handleBare)
	site := AuthMiddleware(db, mux)
	bare := func(method, accept, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, bareAddress, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", accept)
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		site.ServeHTTP(w, r)
		return w
	}
	if w := bare(http.MethodPost, "application/json, text/event-stream", access); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "serverInfo") {
		t.Errorf("the signed-in client at %s: %d %s", bareAddress, w.Code, w.Body.String())
	}
	if w := bare(http.MethodPost, "application/json, text/event-stream", ""); w.Code != http.StatusUnauthorized || !strings.Contains(w.Header().Get("WWW-Authenticate"), "resource_metadata=") {
		t.Errorf("no token at %s is not sent to sign in: %d %q", bareAddress, w.Code, w.Header().Get("WWW-Authenticate"))
	}
	if w := bare(http.MethodGet, "text/html", ""); w.Code != http.StatusMovedPermanently || w.Header().Get("Location") != "/mcp/" {
		t.Errorf("a browser at %s: %d %q", bareAddress, w.Code, w.Header().Get("Location"))
	}
	RevokeAccountToken("user-a", key.ID)
	if w := stream("/mcp/"); w.Code != http.StatusUnauthorized {
		t.Errorf("the token after its key was revoked: %d", w.Code)
	}
}
