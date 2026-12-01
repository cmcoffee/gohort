package admin

// The Site Settings GET must return the stored External URL as it is: it once
// blanked it whenever the Ollama proxy was bound to loopback, and the next
// save of any settings panel wrote the blank back.

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/modelaccess"
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestSettingsReturnTheExternalURLUntouched(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	a.db.Set(WebTable, "external_url", "https://gohort.example")
	a.db.Set(WebTable, "ollama_proxy_port", 11434)
	a.db.Set(WebTable, "ollama_proxy_bind", "127.0.0.1")
	w := httptest.NewRecorder()
	jsonapi.Get(a.db, a.handleGetSettings, a.gate())(w, httptest.NewRequest("GET", "/api/settings", nil))
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["external_url"] != "https://gohort.example" {
		t.Fatalf("external_url came back as %v", got["external_url"])
	}
	if got["ollama_proxy_url"] != "http://localhost:11434" {
		t.Errorf("a loopback-bound proxy should still show localhost: %v", got["ollama_proxy_url"])
	}
}

// The Ollama proxy's key is set here and only here: kept encrypted, never
// sent back (the form says whether one is set), left as it is by a save that
// leaves the field blank, and replaced by one that fills it in.
func TestTheProxyKeyIsSetByAnAdministrator(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	a := &AdminApp{db: db}
	get := func() map[string]any {
		w := httptest.NewRecorder()
		jsonapi.Get(a.db, a.handleGetSettings, a.gate())(w, httptest.NewRequest("GET", "/api/settings", nil))
		var got map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return got
	}
	save := func(body string) {
		t.Helper()
		c := &jsonapi.Call{User: "root", R: httptest.NewRequest("PATCH", "/api/settings", nil)}
		if _, err := a.handleUpdateSettings(c, json.RawMessage(body)); err != nil {
			t.Fatal(err)
		}
	}
	if got := get(); got["_proxy_key_state"] != "Not set: nothing from another machine gets in." {
		t.Errorf("before: %v", got["_proxy_key_state"])
	}
	save(`{"ollama_proxy_key":"proxy-key-0123456789"}`)
	got := get()
	if modelaccess.ProxyKey() != "proxy-key-0123456789" || got["ollama_proxy_key"] != "" || got["_proxy_key_state"] != "Set. Requests from other machines must carry it." {
		t.Errorf("after setting: key %q, form %v %v", modelaccess.ProxyKey(), got["ollama_proxy_key"], got["_proxy_key_state"])
	}
	if b, _ := json.Marshal(got); strings.Contains(string(b), "proxy-key-0123456789") {
		t.Error("the settings sent the key back")
	}
	save(`{"ollama_proxy_key":"","ollama_proxy_enabled":true}`)
	if modelaccess.ProxyKey() != "proxy-key-0123456789" {
		t.Error("a save with the field blank changed the key")
	}
	save(`{"ollama_proxy_key":"proxy-key-new-000000"}`)
	if modelaccess.ProxyKey() != "proxy-key-new-000000" {
		t.Error("a new key did not replace the old")
	}
}
