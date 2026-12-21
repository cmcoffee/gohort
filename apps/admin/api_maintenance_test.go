package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The database browser never answers with a secret, whoever's it is: a
// credential's key, a person's own, a model tier's, an MCP token, the SMTP
// password, the sign-in client secret. Written encrypted, under the key
// shapes their writers use; read as an administrator through the real route.
// An ordinary setting still shows.
func TestTheDatabaseBrowserShowsNoSecret(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return adb }
	RootDB = adb
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })

	secrets := []struct{ table, key, value string }{
		{"secure_api_credentials", "github__secret", "sk-GLOBAL-0001"},
		{"secure_api_credentials", "github__usecret__alice", "sk-PERUSER-0002"},
		{"secure_api_credentials", "@u:bob:openai__secret", "sk-OWNED-0003"},
		{"llm_worker", "api_key", "sk-TIER-0004"},
		{"mcp_personal_servers", "alice/notes__token", "mcp-TOKEN-0005"},
		{"mcp_servers", "search__oauth_client_secret", "mcp-CLIENT-0006"},
		{"mail_config", "password", "smtp-PASS-0007"},
		{"auth_sso", "client_secret", "sso-SECRET-0008"},
		{"auth_sso", "certificate", "sso-CERT-AND-KEY-0009"},
		{"ghost_config", "api_key", "ghost-KEY-0010"},
	}
	for _, s := range secrets {
		adb.CryptSet(s.table, s.key, s.value)
	}
	adb.Set("zz_browse", "default_model", "worker")

	app := &AdminApp{}
	mux := http.NewServeMux()
	app.RegisterRoutes(mux, "")
	get := func(path string) (int, string) {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, "root")})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	for _, s := range secrets {
		code, body := get("/api/db/record?table=" + s.table + "&key=" + strings.ReplaceAll(s.key, "/", "%2F"))
		if strings.Contains(body, s.value) {
			t.Errorf("%s/%s answered with the secret: %s", s.table, s.key, body)
		}
		if code != http.StatusOK || !strings.Contains(body, "not shown here") {
			t.Errorf("%s/%s: %d %s, want the secret's placeholder", s.table, s.key, code, body)
		}
	}
	if code, body := get("/api/db/record?table=zz_browse&key=default_model"); code != http.StatusOK || !strings.Contains(body, "worker") {
		t.Errorf("an ordinary setting no longer shows: %d %s", code, body)
	}
	if code, _ := get("/api/db/record?table=secure_api_credentials&key=nope__secret"); code != http.StatusNotFound {
		t.Errorf("a missing record answered %d, want not found", code)
	}
}

// A maintenance button laid out beside what it acts on asks for its own pass
// by key: a model card's Re-check row lists that tier's pass alone, and the
// group's list without a key still lists all of them.
func TestAMaintenanceListNarrowsToOnePass(t *testing.T) {
	adb := &DBase{Store: kvlite.MemStore()}
	adb.Set(AuthTable, "user:root", AuthUser{Username: "root", Admin: true})
	prevAuth, prevRoot := AuthDB, RootDB
	AuthDB = func() Database { return adb }
	RootDB = adb
	t.Cleanup(func() { AuthDB, RootDB = prevAuth, prevRoot })

	app := &AdminApp{}
	mux := http.NewServeMux()
	app.RegisterRoutes(mux, "")
	keys := func(path string) []string {
		r := httptest.NewRequest("GET", path, nil)
		r.AddCookie(&http.Cookie{Name: "gohort_session", Value: AuthCreateSession(adb, "root")})
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		var rows []struct{ Key string }
		json.Unmarshal(w.Body.Bytes(), &rows)
		var out []string
		for _, r := range rows {
			out = append(out, r.Key)
		}
		return out
	}
	if got := keys("/api/maintenance?group=Models&key=models.remap.lead"); strings.Join(got, ",") != "models.remap.lead" {
		t.Errorf("the Lead card's row lists %v", got)
	}
	if got := keys("/api/maintenance?group=Models"); len(got) != 3 {
		t.Errorf("the Models group lists %v, want all three tiers", got)
	}
}
