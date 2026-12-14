package account

import (
	"bytes"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/oauthsrv"
	"github.com/cmcoffee/snugforge/kvlite"
)

// signinWorld is a deployment with OAuth sign-in on, alice who may make MCP
// keys and owns an app "reading", bob who may not, and one registered client.
func signinWorld(t *testing.T) (*Account, string) {
	t.Helper()
	prevAuth, prevRoot, prevFn, prevApps := AuthDB, RootDB, ListExternalTargetsFn, appTargets
	db := &DBase{Store: kvlite.MemStore()}
	AuthDB = func() Database { return db }
	RootDB = db
	ListExternalTargetsFn = nil
	appTargets = func(user string) []ExternalTarget {
		if user != "alice" {
			return nil
		}
		return []ExternalTarget{{Value: "apptools:reading", Label: "Reading List", Group: "Apps"},
			{Value: "apptools:bob/board", Label: "Board (shared by bob)", Group: "Apps"}}
	}
	SetTunablesDB(db)
	t.Cleanup(func() {
		AuthDB, RootDB, ListExternalTargetsFn, appTargets = prevAuth, prevRoot, prevFn, prevApps
		SetTunablesDB(nil)
	})
	db.Set(WebTable, oauthsrv.SwitchKey, 1.0)
	db.Set(WebTable, "external_url", "https://gohort.example")
	InvalidateTunables()
	AuthSetUser(db, "alice", "pw-alice-1", false)
	AuthSetUser(db, "bob", "pw-bob-123", false)
	RegisterShareableFeature(ShareableFeature{Key: "mcp", Label: "MCP"})
	SetFeatureAllowedUsers(db, "mcp", []string{"alice"})
	T := &Account{}
	T.DB = db.Bucket("account")

	w := httptest.NewRecorder()
	oauthsrv.Register(w, httptest.NewRequest(http.MethodPost, "/oauth/register",
		strings.NewReader(`{"client_name":"Desk <b>Assistant</b>","redirect_uris":["https://client.example/cb"]}`)))
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	client, _ := got["client_id"].(string)
	if client == "" {
		t.Fatalf("registration: %d %s", w.Code, w.Body.String())
	}
	return T, client
}

func withSession(r *http.Request, user string) *http.Request {
	r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(AuthDB(), user)})
	return r
}

// startSignin runs alice's browser through /oauth/authorize for resource
// ("" for the whole server) and returns the sign-in's id.
func startSignin(t *testing.T, client, resource string) string {
	t.Helper()
	p := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://client.example/cb"},
		"code_challenge": {"GNAieU95wUaB8Wi3oq-Q3undmaQcjHvkboZB0bQA-cI"}, "code_challenge_method": {"S256"}, "state": {"s1"}}
	if resource != "" {
		p.Set("resource", resource)
	}
	w := httptest.NewRecorder()
	oauthsrv.Authorize(w, withSession(httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+p.Encode(), nil), "alice"))
	loc := w.Header().Get("Location")
	if !strings.HasPrefix(loc, oauthsrv.ConsentPath+"?req=") {
		t.Fatalf("authorize: %d %q %s", w.Code, loc, w.Body.String())
	}
	return strings.TrimPrefix(loc, oauthsrv.ConsentPath+"?req=")
}

func answer(T *Account, user string, body clientSigninBody) (map[string]any, error) {
	b, _ := json.Marshal(body)
	c := &jsonapi.Call{User: user, R: httptest.NewRequest(http.MethodPost, "/account/api/client-signin", bytes.NewReader(b))}
	out, err := T.handleClientSignin(c, &body)
	m, _ := out.(map[string]any)
	return m, err
}

// The consent page shows its person who is asking and where the access goes,
// and nobody else anything.
func TestTheConsentPageIsItsPersonsAlone(t *testing.T) {
	T, client := signinWorld(t)
	id := startSignin(t, client, "")
	page := consentCard(t, T, id, "alice")
	name, _ := json.Marshal("Desk <b>Assistant</b>") // as the page's data carries it
	if !strings.Contains(page, html.EscapeString(`"client":`+string(name))) ||
		!strings.Contains(page, html.EscapeString(`"host":"client.example"`)) || !strings.Contains(page, "function scopeEditor(") {
		t.Errorf("alice's consent page:\n%s", page)
	}
	if strings.Contains(page, "<b>Assistant</b>") {
		t.Error("the client's name went onto the page as markup")
	}
	if strings.Contains(consentCard(t, T, id, "bob"), "cs-root") {
		t.Error("bob was shown alice's sign-in")
	}
	if _, err := answer(T, "bob", clientSigninBody{Req: id, Approve: true}); err == nil {
		t.Error("bob approved alice's sign-in")
	}
}

// consentCard is the consent page's card as user's browser gets it, out of
// the page's config.
func consentCard(t *testing.T, T *Account, id, user string) string {
	t.Helper()
	w := httptest.NewRecorder()
	T.serveClientSignin(w, withSession(httptest.NewRequest(http.MethodGet, oauthsrv.ConsentPath+"?req="+id, nil), user))
	body := w.Body.String()
	const open = `<script id="ui-config" type="application/json">`
	i := strings.Index(body, open)
	if w.Code != http.StatusOK || i < 0 {
		t.Fatalf("consent page for %s: %d", user, w.Code)
	}
	rest := body[i+len(open):]
	j := strings.Index(rest, "</script>")
	var cfg struct {
		Sections []struct {
			Body struct {
				HTML string `json:"html"`
			} `json:"body"`
		} `json:"sections"`
	}
	if j < 0 || json.Unmarshal([]byte(rest[:j]), &cfg) != nil || len(cfg.Sections) == 0 {
		t.Fatalf("consent page config for %s did not parse", user)
	}
	return cfg.Sections[0].Body.HTML
}

// Approving mints an ordinary MCP key with what was chosen, kept to what
// alice may grant, and sends her back to the client with a code; the sign-in
// is then over.
func TestApprovingMintsAnMCPKey(t *testing.T) {
	T, client := signinWorld(t)
	id := startSignin(t, client, "")
	days := 30
	got, err := answer(T, "alice", clientSigninBody{Req: id, Approve: true, ExpiresDays: &days,
		Scope: &TokenScope{Targets: []string{"apptools:reading", "agent:someone-elses"}, Features: []string{"openai"}}})
	if err != nil {
		t.Fatal(err)
	}
	to, _ := got["redirect"].(string)
	u, _ := url.Parse(to)
	if u.Host != "client.example" || u.Query().Get("code") == "" || u.Query().Get("state") != "s1" {
		t.Errorf("redirect: %q", to)
	}
	keys := ListAccountTokens("alice")
	if len(keys) != 1 {
		t.Fatalf("keys: %+v", keys)
	}
	k := keys[0]
	if !strings.HasPrefix(k.Name, "Desk <b>Assistant</b> (signed in ") || k.Scope == nil || k.Scope.Kind() != KeyKindMCP ||
		!k.Scope.AgentsBindMCP || strings.Join(k.Scope.Targets, ",") != "apptools:reading" || k.Expires == "" {
		t.Errorf("the key: %+v scope %+v", k, k.Scope)
	}
	// The 30 days chosen are how long the client may go unused: the key
	// renews by them each time it is used (AccountToken.Renew).
	if k.RenewDays != 30 {
		t.Errorf("the signed-in key does not renew by the 30 days chosen: %d", k.RenewDays)
	}
	if _, err := answer(T, "alice", clientSigninBody{Req: id, Approve: true}); err == nil {
		t.Error("the sign-in was approved twice")
	}
	if n := len(ListAccountTokens("alice")); n != 1 {
		t.Errorf("a second approval made a key: %d keys", n)
	}
}

// Signed in at an app's address, the key reaches that app alone, whatever was
// posted; an app not offered to the person gets nothing.
func TestAnAppsSigninReachesThatAppAlone(t *testing.T) {
	T, client := signinWorld(t)
	id := startSignin(t, client, "https://gohort.example/mcp/app/board")
	if _, err := answer(T, "alice", clientSigninBody{Req: id, Approve: true,
		Scope: &TokenScope{Targets: []string{"apptools:reading"}}}); err != nil {
		t.Fatal(err)
	}
	k := ListAccountTokens("alice")[0]
	if strings.Join(k.Scope.Targets, ",") != "apptools:bob/board" || k.Scope.Kind() != KeyKindMCP {
		t.Errorf("an app's key: %+v", k.Scope)
	}
	id = startSignin(t, client, "https://gohort.example/mcp/app/nope")
	if _, err := answer(T, "alice", clientSigninBody{Req: id, Approve: true}); err == nil {
		t.Error("a key was made for an app not offered")
	}
	if n := len(ListAccountTokens("alice")); n != 1 {
		t.Errorf("keys after the refusal: %d", n)
	}
}

// Denying makes nothing and sends the browser back refused.
func TestDenyingMakesNothing(t *testing.T) {
	T, client := signinWorld(t)
	id := startSignin(t, client, "")
	got, err := answer(T, "alice", clientSigninBody{Req: id})
	to, _ := got["redirect"].(string)
	if u, _ := url.Parse(to); err != nil || u.Query().Get("error") != "access_denied" {
		t.Errorf("deny: %q %v", to, err)
	}
	if n := len(ListAccountTokens("alice")); n != 0 {
		t.Errorf("denying made %d key(s)", n)
	}
}

// The consent page's script, run against a stand-in DOM: the summary says
// what Approve grants as the boxes change, and Approve and Deny send what the
// handler above expects. Skipped without node.
func TestTheConsentScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	script := filepath.Join(t.TempDir(), "consent.js")
	src := clientSigninHelpersJS + scopeEditorJS + clientSigninJS
	if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(node, filepath.Join("testdata", "client_signin_harness.js"), script).CombinedOutput()
	if err != nil || strings.Contains(string(out), "FAIL") || !strings.Contains(string(out), "PASS") {
		t.Fatalf("harness: %v\n%s", err, out)
	}
}
