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
	"github.com/cmcoffee/snugforge/kvlite"
)

func TestSettingsReturnTheExternalURLUntouched(t *testing.T) {
	a := &AdminApp{db: &DBase{Store: kvlite.MemStore()}}
	a.db.Set(WebTable, "external_url", "https://gohort.example")
	w := httptest.NewRecorder()
	jsonapi.Get(a.db, a.handleGetSettings, a.gate())(w, httptest.NewRequest("GET", "/api/settings", nil))
	var got map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &got)
	if got["external_url"] != "https://gohort.example" {
		t.Fatalf("external_url came back as %v", got["external_url"])
	}
}

// The Ollama proxy is gone. Its settings left behind in the store are not
// sent to the page, and a save from a page still carrying its fields (one
// open from before the update) goes through, the fields ignored.
func TestTheOllamaProxySettingsAreGone(t *testing.T) {
	db := &DBase{Store: kvlite.MemStore()}
	prev := AuthDB
	AuthDB = func() Database { return db }
	t.Cleanup(func() { AuthDB = prev })
	a := &AdminApp{db: db}
	a.db.Set(WebTable, "ollama_proxy_port", 11435)
	a.db.Set(WebTable, "ollama_proxy_enabled", true)
	w := httptest.NewRecorder()
	jsonapi.Get(a.db, a.handleGetSettings, a.gate())(w, httptest.NewRequest("GET", "/api/settings", nil))
	if body := w.Body.String(); strings.Contains(body, "ollama") || strings.Contains(body, "proxy_key") {
		t.Errorf("the settings still carry the proxy: %s", body)
	}
	c := &jsonapi.Call{User: "root", R: httptest.NewRequest("PATCH", "/api/settings", nil)}
	if _, err := a.handleUpdateSettings(c, json.RawMessage(`{"ollama_proxy_enabled":false,"ollama_proxy_bind":"10.0.0.1","ollama_proxy_key":"k","service_name":"Gohort here"}`)); err != nil {
		t.Fatalf("a save carrying the old proxy fields: %v", err)
	}
	var name string
	a.db.Get(WebTable, "service_name", &name)
	var enabled bool
	a.db.Get(WebTable, "ollama_proxy_enabled", &enabled)
	if name != "Gohort here" || !enabled {
		t.Errorf("the save: service_name %q, the old proxy switch touched: %v", name, !enabled)
	}
}
