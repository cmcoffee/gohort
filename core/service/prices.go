package service

// product.lookup is a store's offers for a product: what it costs there,
// whether it is in stock, and where to buy it. Each store is a connector
// (its address, its key, where in its reply the fields are), so a store is
// added as data; the Prices tie-in says which stores agents' find_prices
// asks, all at once, and the answers come back as one list in one shape.

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/cmcoffee/gohort/core"
)

// PricesTable holds the Prices tie-in: the stores find_prices asks, under
// "connectors".
const PricesTable = "prices_config"

// ProductLookup is the contract a store connector gives.
const ProductLookup = "product.lookup"

// Offer is one store's offer for a product. Price is in Currency when the
// store says; InStock is nil when it does not say.
type Offer struct {
	Title     string  `json:"title"`
	Price     float64 `json:"price"`
	Currency  string  `json:"currency,omitempty"`
	InStock   *bool   `json:"in_stock,omitempty"`
	Store     string  `json:"store,omitempty"`
	URL       string  `json:"url"`
	Condition string  `json:"condition,omitempty"`
	Delivery  string  `json:"delivery,omitempty"`
	UPC       string  `json:"upc,omitempty"`
	EAN       string  `json:"ean,omitempty"`
}

func init() {
	register(Contract{
		Name: ProductLookup,
		About: "A store's offers for a product. offers is a list of objects: title, price (a number), url (where to buy it), and when the store says: currency, in_stock (true or false), store, condition, delivery, upc and ean. " +
			"A price given as text (\"$1,299.99\") is read as its number, and in stock as yes or no from words such as \"available\" or \"sold out\".",
		Checks: "offers is a list, and every offer in it has a price and an http or https address. The test, a lookup of a common product, must find at least one.",
		Where:  "Admin > Services > Store Prices: \"Look up prices with\"",
		Gives:  "Store Prices",
		Inputs: []Port{
			{Name: "query", Type: TypeText, Required: true},
			{Name: "count", Type: TypeNumber},
		},
		Outputs: []Port{{Name: "offers", Type: TypeJSON, Required: true}},
		Units:   []string{"lookup"},
		Test:    map[string]any{"query": "usb c cable", "count": 3},
		Check:   checkOffers,
		tidy:    tidyOffers,
		testCheck: func(r Result) error {
			if offers, _ := Offers(r); len(offers) == 0 {
				return fmt.Errorf("a lookup of a common product found nothing: check where the offers are read from")
			}
			return nil
		},
		units: func(map[string]any, Result) float64 { return 1 },
	})
	RegisterChatTool(new(findPricesTool))
}

// Offers reads a product.lookup result.
func Offers(r Result) ([]Offer, error) {
	var out []Offer
	if err := json.Unmarshal([]byte(r["offers"].Text), &out); err != nil {
		return nil, fmt.Errorf("the offers are not a list of title, price and url: %v", err)
	}
	return out, nil
}

// checkOffers refuses offers with no price or no web address: the spec
// reads one of them from the wrong place.
func checkOffers(r Result) error {
	var raw []map[string]any
	if err := json.Unmarshal([]byte(r["offers"].Text), &raw); err != nil {
		return fmt.Errorf("the offers are not a list of title, price and url: %v", err)
	}
	for i, o := range raw {
		if _, ok := o["price"].(float64); !ok {
			return fmt.Errorf("offer %d has no price (%v): check which field price is read from", i+1, o["price"])
		}
		if u, _ := o["url"].(string); !webLink(u) {
			return fmt.Errorf("offer %d has no web address (%q): check which field url is read from", i+1, u)
		}
	}
	return nil
}

// tidyOffers settles offers as every store's are: a price given as text read
// as its number, in stock read from the words stores use, a link given
// relative to the store made whole, every other field as text, and an offer
// with neither title nor link left out.
func tidyOffers(r Result, base string) Result {
	var raw []map[string]any
	if err := json.Unmarshal([]byte(r["offers"].Text), &raw); err != nil || len(raw) == 0 {
		return r
	}
	origin := ""
	if u, err := url.Parse(strings.TrimSpace(base)); err == nil && u.Host != "" {
		origin = u.Scheme + "://" + u.Host
	}
	out := make([]map[string]any, 0, len(raw))
	for _, o := range raw {
		t := map[string]any{}
		for k, v := range o {
			switch k {
			case "price":
				if p, ok := priceOf(v); ok {
					t[k] = p
					// A price given as text says its currency when the
					// store gives none apart: "$9.99", "9,99 EUR".
					if cur := currencyIn(v); cur != "" && textOf(o["currency"]) == "" {
						t["currency"] = cur
					}
				} else if v != nil {
					t[k] = v
				}
			case "in_stock":
				if b, ok := inStockOf(v); ok {
					t[k] = b
				}
			default:
				if s := plainText(textOf(v)); s != "" {
					t[k] = s
				}
			}
		}
		if u, _ := t["url"].(string); u != "" {
			t["url"] = wholeLink(u, origin)
		}
		if t["title"] == nil && t["url"] == nil {
			continue
		}
		if t["title"] == nil {
			t["title"] = t["url"]
		}
		out = append(out, t)
	}
	b, _ := json.Marshal(out)
	r["offers"] = Value{Text: string(b)}
	return r
}

// priceText is a price written as text: a currency sign or code around a
// number with thousands separators.
var priceText = regexp.MustCompile(`-?\d[\d,]*(?:\.\d+)?`)

// priceOf reads a price: a number, or the first number in text ("$1,299.99",
// "1299.99 USD").
func priceOf(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0) && x >= 0
	case string:
		m := priceText.FindString(x)
		if m == "" {
			return 0, false
		}
		p, err := strconv.ParseFloat(strings.ReplaceAll(m, ",", ""), 64)
		return p, err == nil && p >= 0
	}
	return 0, false
}

// currencySign is a currency written beside a price: a sign, or a
// three-letter code.
var currencySign = regexp.MustCompile(`[$€£¥₹₩]|\b[A-Z]{3}\b`)

// currencyIn is the currency a price written as text names, or "".
func currencyIn(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return currencySign.FindString(s)
}

// inStockOf reads whether an offer is in stock from what a store says: a
// yes or no, or the words stores use for each. Anything else says nothing.
func inStockOf(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case float64:
		return x > 0, true
	case string:
		s := strings.ToLower(strings.Join(strings.FieldsFunc(x, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9')
		}), " "))
		switch s {
		case "true", "yes", "1", "in stock", "instock", "available", "available online", "in store", "limited stock", "low stock":
			return true, true
		case "false", "no", "0", "out of stock", "outofstock", "sold out", "soldout", "unavailable", "not available", "discontinued", "backorder", "backordered", "pre order", "preorder":
			return false, true
		}
	}
	return false, false
}

// textOf is a field's value as text: numbers without a trailing .0, a list
// joined, an object as JSON.
func textOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	case []any:
		var parts []string
		for _, e := range x {
			if s := textOf(e); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, ", ")
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// PriceConnectors are the stores find_prices asks: the ones the Store Prices page
// names that give product.lookup and have no change waiting.
func PriceConnectors(db Database) []string {
	if db == nil {
		return nil
	}
	var names []string
	db.Get(PricesTable, "connectors", &names)
	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		if c, ok := GetConnector(db, n); ok && c.Kind == Kind && Provides(c, ProductLookup) && !held(n) {
			out = append(out, n)
		}
	}
	return out
}

// SetPriceConnectors makes names the stores find_prices asks. Each must give
// product.lookup. Saving accepts a change waiting on any of them, as saving
// any page that names a connector does.
func SetPriceConnectors(db Database, names []string) error {
	var keep []string
	seen := map[string]bool{}
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		c, ok := GetConnector(db, n)
		if !ok || c.Kind != Kind || !Provides(c, ProductLookup) {
			return fmt.Errorf("no store connector named %q: a store is a connector that gives product.lookup", n)
		}
		keep = append(keep, n)
	}
	db.Set(PricesTable, "connectors", keep)
	AcceptChanges(db, keep...)
	return nil
}

// PriceLookup is what one lookup across stores found: every store's offers,
// how many came from each store asked (by its title), and the stores that
// failed, with why.
type PriceLookup struct {
	Offers []Offer
	Found  map[string]int
	Failed map[string]string
	Asked  []string
}

// priceStoreWait is how long one store is given to answer.
var priceStoreWait = 25 * time.Second

// LookupPrices asks every store named for query at once, each for at most
// count offers (its own default when count is 0), and gives the offers as
// one list: those in stock or not saying first, then those out of stock,
// each run cheapest first. An offer that names no store is named for the
// connector it came from.
func LookupPrices(ctx context.Context, sess *ToolSession, names []string, query string, count int) PriceLookup {
	out := PriceLookup{Found: map[string]int{}, Failed: map[string]string{}, Asked: names}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, name := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			title := name
			c, ok := GetConnector(RootDB, name)
			if ok {
				title = c.Title()
			}
			in := map[string]any{"query": query}
			if count > 0 {
				in["count"] = count
			}
			cctx, cancel := context.WithTimeout(ctx, priceStoreWait)
			defer cancel()
			res, err := Call(cctx, sess, name, ProductLookup, in)
			var offers []Offer
			if err == nil {
				offers, err = Offers(res)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.Failed[title] = err.Error()
				return
			}
			n := count
			if n <= 0 && ok {
				n, _ = strconv.Atoi(Default(c, ProductLookup, "count"))
			}
			if n > 0 && len(offers) > n {
				offers = offers[:n]
			}
			out.Found[title] = len(offers)
			for _, o := range offers {
				if strings.TrimSpace(o.Store) == "" {
					o.Store = title
				}
				out.Offers = append(out.Offers, o)
			}
		}(name)
	}
	wg.Wait()
	sort.SliceStable(out.Offers, func(i, j int) bool {
		a, b := out.Offers[i], out.Offers[j]
		if ao, bo := soldOut(a), soldOut(b); ao != bo {
			return bo
		}
		return a.Price < b.Price
	})
	return out
}

func soldOut(o Offer) bool { return o.InStock != nil && !*o.InStock }

// Text is the lookup as an agent reads it: one numbered offer per line with
// its address under it, then the stores that found nothing or failed.
func (p PriceLookup) Text(query string) string {
	var b strings.Builder
	answered := 0
	for _, n := range p.Found {
		if n > 0 {
			answered++
		}
	}
	fmt.Fprintf(&b, "Offers for %q from %d of %d store(s), in stock first, cheapest first. Prices are as each store gave them, in its own currency; check the store's page before quoting one as final.\n", query, answered, len(p.Asked))
	for i, o := range p.Offers {
		price := strconv.FormatFloat(o.Price, 'f', 2, 64)
		switch cur := strings.TrimSpace(o.Currency); {
		case cur == "":
		case len([]rune(cur)) == 1:
			price = cur + price
		default:
			price += " " + cur
		}
		stock := "stock not said"
		if o.InStock != nil {
			stock = "in stock"
			if !*o.InStock {
				stock = "out of stock"
			}
		}
		fmt.Fprintf(&b, "\n%d. %s - %s - %s - %s\n   %s", i+1, price, strings.TrimSpace(o.Title), o.Store, stock, o.URL)
		var more []string
		for _, kv := range [][2]string{{"condition", o.Condition}, {"delivery", o.Delivery}, {"UPC", o.UPC}, {"EAN", o.EAN}} {
			if strings.TrimSpace(kv[1]) != "" {
				more = append(more, kv[0]+" "+strings.TrimSpace(kv[1]))
			}
		}
		if len(more) > 0 {
			b.WriteString("\n   " + strings.Join(more, "; "))
		}
	}
	if len(p.Offers) == 0 {
		b.WriteString("\nNo store had an offer for it.")
	}
	var quiet []string
	for _, name := range p.Asked {
		title := name
		if c, ok := GetConnector(RootDB, name); ok {
			title = c.Title()
		}
		if why, failed := p.Failed[title]; failed {
			fmt.Fprintf(&b, "\n%s could not be asked: %s", title, why)
		} else if p.Found[title] == 0 {
			quiet = append(quiet, title)
		}
	}
	if len(quiet) > 0 && len(p.Offers) > 0 {
		b.WriteString("\nNo offers from: " + strings.Join(quiet, ", "))
	}
	return b.String()
}

// findPricesTool is find_prices: every store the Store Prices page names, asked at
// once.
type findPricesTool struct{}

func (t *findPricesTool) Name() string { return "find_prices" }

func (t *findPricesTool) Desc() string {
	return "Look up what a product costs right now at the stores connected for prices, all asked at once: price, stock, condition, delivery and where to buy it, in stock first and cheapest first. " +
		"Name the product as a shopper would search for it (brand, model, size), or give its UPC or EAN. Use this rather than reading store pages when you need current prices."
}

func (t *findPricesTool) Params() map[string]ToolParam {
	return map[string]ToolParam{
		"query": {Type: "string", Description: "The product, as a shopper would search for it (brand, model, size), or its UPC or EAN. Required."},
		"count": {Type: "number", Description: "At most this many offers from each store. Leave it out for each store's own number."},
	}
}

func (t *findPricesTool) Caps() []Capability { return []Capability{CapNetwork} }

// IsInternetTool keeps it out of a private-mode session: it asks stores on
// the internet.
func (t *findPricesTool) IsInternetTool() bool { return true }

// stores are the stores this session may reach.
func (t *findPricesTool) stores(sess *ToolSession) []string {
	var out []string
	for _, n := range PriceConnectors(RootDB) {
		if sess.ConnectionBarred(n) == nil {
			out = append(out, n)
		}
	}
	return out
}

// SchemaWithSession offers the tool only while the Store Prices page names a store
// this session may reach.
func (t *findPricesTool) SchemaWithSession(sess *ToolSession) (string, map[string]ToolParam) {
	if len(t.stores(sess)) == 0 {
		return "", nil
	}
	return t.Desc(), t.Params()
}

func (t *findPricesTool) Run(args map[string]any) (string, error) {
	return t.RunWithSession(args, nil)
}

func (t *findPricesTool) RunWithSession(args map[string]any, sess *ToolSession) (string, error) {
	query, _ := args["query"].(string)
	if query = strings.TrimSpace(query); query == "" {
		return "", fmt.Errorf("say what product to look up in query")
	}
	stores := t.stores(sess)
	if len(stores) == 0 {
		return "", fmt.Errorf("find_prices has no stores to ask: an administrator connects them under Admin > Services > Store Prices")
	}
	count := 0
	if n, ok := args["count"].(float64); ok && n > 0 {
		count = int(n)
	}
	ctx := context.Background()
	if sess != nil {
		ctx = sess.Context()
	}
	return LookupPrices(ctx, sess, stores, query, count).Text(query), nil
}
