package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	. "github.com/cmcoffee/gohort/core"
)

// storeConnector saves a store at a fake server answering body, its offers
// read with fields.
func storeConnector(t *testing.T, name, body string, fields map[string]any) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("q") == "" {
			http.Error(w, "no query", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	spec := map[string]any{
		"provider": map[string]any{"transport": "http", "base_url": srv.URL, "auth": map[string]any{"none": true},
			"operations": map[string]any{"find": map[string]any{"url": "/find?q={query}"}}},
		"provides": []any{map[string]any{"capability": ProductLookup, "steps": []any{map[string]any{"call": "find"}},
			"output": map[string]any{"offers": map[string]any{"path": "items", "fields": fields}}}},
	}
	raw, _ := json.Marshal(spec)
	if err := SaveConnector(RootDB, Connector{Name: name, Kind: Kind, Spec: raw, DisplayName: strings.ToUpper(name[:1]) + name[1:]}); err != nil {
		t.Fatal(err)
	}
}

// Offers are settled as every store's are: a price written as text read as
// its number and its currency, stock read from a store's words, a link
// relative to the store made whole, other fields as text, and an offer with
// neither title nor link left out.
func TestAStoresOffersAreReadTheSameWay(t *testing.T) {
	r := Result{"offers": Value{Text: `[
		{"title":"Cable A","price":"$1,299.99","in_stock":"Sold Out","url":"/p/1","upc":889842,"delivery":0},
		{"title":"Cable B","price":7.5,"currency":"EUR","in_stock":"available","url":"https://shop.example/b"},
		{"title":"Cable C","price":"12,50 EUR","in_stock":"maybe","url":"https://shop.example/c"},
		{"price":"$3"}
	]`}}
	r = tidyOffers(r, "https://api.shop.example/v1")
	if err := checkOffers(r); err != nil {
		t.Fatalf("settled offers fail their check: %v", err)
	}
	os, err := Offers(r)
	if err != nil || len(os) != 3 {
		t.Fatalf("three offers, the empty one left out: %+v %v", os, err)
	}
	a, b, c := os[0], os[1], os[2]
	if a.Price != 1299.99 || a.Currency != "$" || a.InStock == nil || *a.InStock || a.URL != "https://api.shop.example/p/1" || a.UPC != "889842" || a.Delivery != "0" {
		t.Errorf("a price, stock and link written the store's way: %+v", a)
	}
	if b.Price != 7.5 || b.Currency != "EUR" || b.InStock == nil || !*b.InStock {
		t.Errorf("a store's own currency is kept: %+v", b)
	}
	if c.Currency != "EUR" || c.InStock != nil {
		t.Errorf("words that do not say leave stock unsaid: %+v", c)
	}

	for _, bad := range []string{`[{"title":"x","price":"call us","url":"https://s.example/x"}]`, `[{"title":"x","price":3,"url":"s.example/x"}]`} {
		if err := checkOffers(tidyOffers(Result{"offers": Value{Text: bad}}, "")); err == nil {
			t.Errorf("an offer with no price or no address passes: %s", bad)
		}
	}
}

// find_prices asks every store the Store Prices page names at once and gives one
// list, in stock first and cheapest first, each offer named for its store;
// a store that fails is said, not hidden. With no store named it is not
// offered at all.
func TestFindPricesAsksEveryStoreAtOnce(t *testing.T) {
	world(t)
	tool := new(findPricesTool)
	if desc, _ := tool.SchemaWithSession(nil); desc != "" {
		t.Fatal("find_prices is offered with no store to ask")
	}
	storeConnector(t, "alpha", `{"items":[{"name":"Cable 2m","cost":"$9.99","stock":"in stock","href":"https://alpha.example/2m"},{"name":"Cable 1m","cost":"$4.50","stock":"sold out","href":"https://alpha.example/1m"}]}`,
		map[string]any{"title": "name", "price": "cost", "in_stock": "stock", "url": "href"})
	storeConnector(t, "beta", `{"items":[{"name":"Cable 2m","cost":8.25,"seller":"Corner Shop","href":"https://beta.example/x"}]}`,
		map[string]any{"title": "name", "price": "cost", "store": "seller", "url": "href"})
	storeConnector(t, "broken", `{"items":[{"name":"Cable","href":"https://broken.example/x"}]}`,
		map[string]any{"title": "name", "url": "href"})
	if err := SetPriceConnectors(RootDB, []string{"alpha", "nowhere"}); err == nil {
		t.Fatal("a name that is no store was taken")
	}
	if err := SetPriceConnectors(RootDB, []string{"alpha", "beta", "broken", "alpha"}); err != nil {
		t.Fatal(err)
	}
	if got := PriceConnectors(RootDB); strings.Join(got, ",") != "alpha,beta,broken" {
		t.Fatalf("the stores asked: %v", got)
	}
	if uses := TieIns(RootDB)["beta"]; len(uses) != 1 || uses[0] != "Store Prices" {
		t.Errorf("a store asked says the Store Prices page uses it: %v", uses)
	}
	if desc, params := tool.SchemaWithSession(nil); desc == "" || params["query"].Type != "string" {
		t.Fatal("find_prices is not offered with stores to ask")
	}

	got := LookupPrices(context.Background(), nil, PriceConnectors(RootDB), "cable", 0)
	if len(got.Offers) != 3 {
		t.Fatalf("three offers from the two stores that answered: %+v", got.Offers)
	}
	order := []string{}
	for _, o := range got.Offers {
		order = append(order, o.Store+" "+o.Title)
	}
	if strings.Join(order, "|") != "Corner Shop Cable 2m|Alpha Cable 2m|Alpha Cable 1m" {
		t.Errorf("in stock first, cheapest first, sold out last, named for their store: %v", order)
	}
	if got.Found["Alpha"] != 2 || got.Found["Beta"] != 1 || got.Failed["Broken"] == "" {
		t.Errorf("what each store gave: found %v failed %v", got.Found, got.Failed)
	}

	out, err := tool.RunWithSession(map[string]any{"query": "cable"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"from 2 of 3 store(s)", "1. 8.25 - Cable 2m - Corner Shop - stock not said\n   https://beta.example/x",
		"2. $9.99 - Cable 2m - Alpha - in stock", "3. $4.50 - Cable 1m - Alpha - out of stock", "Broken could not be asked: "} {
		if !strings.Contains(out, want) {
			t.Errorf("the agent's list lacks %q:\n%s", want, out)
		}
	}
	if _, err := tool.RunWithSession(map[string]any{"query": "  "}, nil); err == nil {
		t.Error("a lookup of nothing is asked")
	}
	if names := AgentConnections(RootDB); strings.Join(names, ",") != "alpha,beta,broken" {
		t.Errorf("the stores are connections an agent's tools reach: %v", names)
	}

	SetPriceConnectors(RootDB, nil)
	if desc, _ := tool.SchemaWithSession(nil); desc != "" {
		t.Error("find_prices is still offered with every store taken off")
	}
}
