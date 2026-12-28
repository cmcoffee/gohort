package admin

// Prices: which stores (connectors that give product.lookup) agents'
// find_prices asks. A store's key is on its own connector, set from its row's
// Settings under Connectors, since the page names several.

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/service"
	ui "github.com/cmcoffee/gohort/core/ui"
)

func (a *AdminApp) registerPricesRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/api/prices", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handlePrices, a.gate()),
		"POST": jsonapi.Post(a.db, a.handlePricesSave, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/prices/test", jsonapi.Post(a.db, a.handlePricesTest, a.gate()))
}

// pricesForm is what the Store Prices page shows and posts: the stores asked.
type pricesForm struct {
	Connectors []string `json:"connectors"`
}

func (a *AdminApp) handlePrices(c *jsonapi.Call) (any, error) {
	var f pricesForm
	if a.db != nil {
		a.db.Get(service.PricesTable, "connectors", &f.Connectors)
	}
	if f.Connectors == nil {
		f.Connectors = []string{}
	}
	return f, nil
}

func (a *AdminApp) handlePricesSave(c *jsonapi.Call, f pricesForm) (any, error) {
	if a.db == nil {
		return nil, jsonapi.BadRequest("no database")
	}
	if err := service.SetPriceConnectors(a.db, f.Connectors); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	adminChange(c.R, activity.Settings, "set the stores find_prices asks to %q", strings.Join(f.Connectors, ", "))
	return jsonapi.Empty(http.StatusNoContent), nil
}

// pricesTestQuery is what Test looks up: a product every store sells.
const pricesTestQuery = "usb c cable"

// handlePricesTest looks up a common product at the stores ticked on the
// form, saved or not, and says what each gave.
func (a *AdminApp) handlePricesTest(c *jsonapi.Call, f pricesForm) (any, error) {
	var names []string
	for _, n := range f.Connectors {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return testResultBody(false, "", "tick a store to test first"), nil
	}
	ctx := c.R.Context()
	for _, n := range names {
		conn, ok := GetConnector(RootDB, n)
		if !ok || conn.Kind != service.Kind || !service.Provides(conn, service.ProductLookup) {
			return testResultBody(false, "", fmt.Sprintf("%s is not a store connector: a store gives product.lookup", n)), nil
		}
		var end func()
		ctx, end = service.Preview(ctx, n)
		defer end()
	}
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	got := service.LookupPrices(ctx, nil, names, pricesTestQuery, 3)
	var lines []string
	ok := true
	for _, n := range names {
		title := n
		if conn, found := GetConnector(RootDB, n); found {
			title = conn.Title()
		}
		if why, failed := got.Failed[title]; failed {
			ok = false
			lines = append(lines, title+": failed: "+why)
			continue
		}
		count := got.Found[title]
		if count == 0 {
			ok = false
			lines = append(lines, title+": found nothing for "+pricesTestQuery+": check where its offers are read from")
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %d offer(s)", title, count))
	}
	msg := "Looked up " + pricesTestQuery + ".\n" + strings.Join(lines, "\n")
	if len(got.Offers) > 0 {
		o := got.Offers[0]
		msg += fmt.Sprintf("\nFirst offer: %.2f %s, %s, at %s", o.Price, o.Currency, o.Title, o.Store)
	}
	if !ok {
		return testResultBody(false, "", msg), nil
	}
	return testResultBody(true, msg, ""), nil
}

// pricesFormFields are the Store Prices page's choices: every store connector.
func pricesFormFields() []ui.FormField {
	return []ui.FormField{{
		Field: "connectors", Label: "Look up prices with", Type: "checklist",
		Options: serviceProviderOptions(service.ProductLookup, "Look up prices"),
		Help:    "The stores find_prices asks, all at once. Add a store from a template with Add a store...; its key is set on its row under Connectors.",
		Detail: "Each store is a connector that gives product.lookup: its address, its key, and where in its reply the title, price, stock and link are. find_prices asks every store ticked here at once and gives agents one list, in stock first and cheapest first. " +
			"An agent is offered find_prices only while at least one store is ticked, and reaches the stores its credential scope allows. " +
			"A store's key goes under Settings on its row in Administrator > Services > Connectors. Test looks up a common product at the ticked stores, saved or not.",
	}}
}
