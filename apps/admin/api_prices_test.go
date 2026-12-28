package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/service"
	"github.com/cmcoffee/snugforge/kvlite"
)

// The Store Prices page names the stores find_prices asks: only a connector that
// looks up prices is taken, what is saved reads back, and Test with nothing
// ticked says to tick a store rather than reporting a lookup of nothing.
func TestThePricesPageNamesStores(t *testing.T) {
	saved := RootDB
	RootDB = &DBase{Store: kvlite.MemStore()}
	t.Cleanup(func() { RootDB = saved })
	a := &AdminApp{db: RootDB.(*DBase)}
	sub := http.NewServeMux()
	a.registerPricesRoutes(sub)

	store, _ := json.Marshal(map[string]any{
		"provider": map[string]any{"transport": "http", "base_url": "https://shop.example", "auth": map[string]any{"none": true},
			"operations": map[string]any{"find": map[string]any{"url": "/find?q={query}"}}},
		"provides": []any{map[string]any{"capability": service.ProductLookup, "steps": []any{map[string]any{"call": "find"}},
			"output": map[string]any{"offers": map[string]any{"path": "items", "fields": map[string]any{"title": "name", "price": "cost", "url": "href"}}}}},
	})
	if err := SaveConnector(RootDB, Connector{Name: "shop", Kind: service.Kind, Spec: store}); err != nil {
		t.Fatal(err)
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		sub.ServeHTTP(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)))
		return w
	}
	if w := post("/api/prices", `{"connectors":["nothing-here"]}`); w.Code != http.StatusBadRequest {
		t.Errorf("a name that is no store was saved: %d %s", w.Code, w.Body.String())
	}
	if w := post("/api/prices", `{"connectors":["shop"]}`); w.Code >= 300 {
		t.Fatalf("saving a store: %d %s", w.Code, w.Body.String())
	}
	w := httptest.NewRecorder()
	sub.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/prices", nil))
	if !strings.Contains(w.Body.String(), `"connectors":["shop"]`) {
		t.Errorf("the saved stores read back: %s", w.Body.String())
	}
	if got := service.PriceConnectors(RootDB); len(got) != 1 || got[0] != "shop" {
		t.Errorf("find_prices asks: %v", got)
	}
	if w := post("/api/prices/test", `{"connectors":[]}`); !strings.Contains(w.Body.String(), "tick a store") {
		t.Errorf("Test with nothing ticked: %s", w.Body.String())
	}
	if opts := pricesFormFields()[0].Options; len(opts) != 1 || opts[0].Value != "shop" {
		t.Errorf("the page offers the store connectors: %+v", opts)
	}
}
