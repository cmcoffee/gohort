package admin

// Overview > Spending by person: what each person spent this month, from the
// per-person ledger (core/costledger), and their monthly limit. The default
// limit applies to everyone; an override on a person's row replaces it for
// them. A person may set a lower one of their own (Account, Spending), which
// the Limit column shows when it is what holds. Unset means no limit.

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/costledger"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

func (a *AdminApp) registerSpendingRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/api/spending/default", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleSpendingDefault, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleSpendingDefaultSave, a.gate()),
	}.Serve)
	sub.HandleFunc("/api/spending/people", jsonapi.Get(a.db, a.handleSpendingPeople, a.gate()))
	sub.HandleFunc("/api/spending/override", jsonapi.Post(a.db, a.handleSpendingOverride, a.gate()))
	sub.HandleFunc("/api/spending/billing-tag", jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleBillingTag, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleBillingTagSave, a.gate()),
	}.Serve)
}

// spendingSection is the Cost tab's per-person spending and limits.
func spendingSection() ui.Section {
	return ui.Section{
		Title:    "Spending by Person",
		Subtitle: "What each person spent this month, and the most they may spend in a month.",
		Detail: "Spending is what is priced: model use at the rates under Prices below, and each call through a priced credential or connector, charged to the person it was done for (the signed-in person, or the owner of the key that asked). A local model priced at 0 costs nothing.\n\n" +
			"Once a person reaches their limit, work that costs money stops until the month turns over or the limit is raised: a new turn is refused, a turn under way finishes on the worker model, and a priced call is not sent. At 80% they are told once. A person can set a lower limit of their own, and a limit per API key, on their Account page. Blank or 0 is no limit.",
		Body: ui.Stack{Children: []ui.Component{
			ui.FormPanel{
				Source: "api/spending/default",
				Fields: []ui.FormField{{Field: "default_cap", Label: "Default monthly limit ($)", Type: "number", Decimals: 2, Min: 0,
					Help: "For everyone without a limit of their own below. Blank or 0: no limit."}},
			},
			ui.Table{
				Source:    "api/spending/people",
				RowKey:    "person",
				EmptyText: "Nobody has an account yet.",
				Columns: []ui.Col{
					{Field: "person", Label: "Person", Flex: 2},
					{Field: "spent", Label: "This month"},
					{Field: "limit", Label: "Limit", Mute: true, Flex: 2},
					{Field: "billing", Mute: true, Line: 2},
				},
				RowActions: []ui.RowAction{{Type: "number", Label: "Limit ($)", Field: "override", Decimals: 2,
					PlaceholderField: "default", PostTo: "api/spending/override"},
					ui.ModalActionIf("Billing tag", "billing_on", "", billingTagForm())},
			},
		}},
	}
}

func (a *AdminApp) handleSpendingDefault(c *jsonapi.Call) (any, error) {
	return map[string]float64{"default_cap": costledger.DefaultCap()}, nil
}

func (a *AdminApp) handleSpendingDefaultSave(c *jsonapi.Call, in struct {
	DefaultCap float64 `json:"default_cap"`
}) (any, error) {
	if in.DefaultCap < 0 {
		return nil, jsonapi.BadRequest("a limit cannot be below 0")
	}
	costledger.SetDefaultCap(in.DefaultCap)
	RecordActivity(c.R, activity.Settings, c.User, "set the default monthly spending limit to "+spendDollars(in.DefaultCap))
	return map[string]float64{"default_cap": in.DefaultCap}, nil
}

// spendingRow is one person on Spending by person.
type spendingRow struct {
	Person   string   `json:"person"`
	Spent    string   `json:"spent"`
	Limit    string   `json:"limit"`
	Override *float64 `json:"override"`
	Default  string   `json:"default"`
	// Billing is the line under the name while a Bedrock tier bills each
	// person separately: the tag their calls carry. BillingOn shows the
	// Billing tag button then.
	Billing   string `json:"billing,omitempty"`
	BillingOn bool   `json:"billing_on,omitempty"`
}

// handleSpendingPeople is every account, with this month's spending, the
// limit that holds for them and who set it, and the administrator's override.
func (a *AdminApp) handleSpendingPeople(c *jsonapi.Call) (any, error) {
	month := costledger.ThisMonth()
	spent := map[string]float64{}
	for _, s := range costledger.MonthSpends(month) {
		spent[s.Person] = s.Total
	}
	people := map[string]bool{}
	if AuthDB != nil && AuthDB() != nil {
		for _, u := range AuthListUsers(AuthDB()) {
			people[u.Username] = true
		}
	}
	for p := range spent {
		people[p] = true
	}
	def := costledger.DefaultCap()
	defText := ""
	if def > 0 {
		defText = strings.TrimPrefix(spendDollars(def), "$")
	}
	billing := a.billsEachPerson()
	rows := []spendingRow{}
	for p := range people {
		row := spendingRow{Person: p, Spent: spendDollars(spent[p]), Default: defText, Limit: spendLimitText(p)}
		if billing {
			row.BillingOn, row.Billing = true, billingTagText(p)+untaggedText(month, p)
		}
		if o := costledger.PersonOverride(p); o > 0 {
			row.Override = &o
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool {
		if spent[rows[i].Person] != spent[rows[j].Person] {
			return spent[rows[i].Person] > spent[rows[j].Person]
		}
		return rows[i].Person < rows[j].Person
	})
	return rows, nil
}

func (a *AdminApp) handleSpendingOverride(c *jsonapi.Call, in struct {
	Person   string   `json:"person"`
	Override *float64 `json:"override"`
}) (any, error) {
	p := strings.TrimSpace(in.Person)
	if p == "" {
		return nil, jsonapi.BadRequest("person required")
	}
	v := 0.0
	if in.Override != nil {
		v = *in.Override
	}
	if v < 0 {
		return nil, jsonapi.BadRequest("a limit cannot be below 0")
	}
	costledger.SetPersonOverride(p, v)
	what := "the default"
	if v > 0 {
		what = spendDollars(v)
	}
	RecordActivity(c.R, activity.Settings, c.User, "set the monthly spending limit of "+p+" to "+what)
	return map[string]any{"person": p, "limit": spendLimitText(p)}, nil
}

// limitText is the limit that holds for person and who set it.
func spendLimitText(person string) string {
	held, own, admin := costledger.PersonCap(person), costledger.OwnCap(person), costledger.AdminCap(person)
	switch {
	case held <= 0:
		return "none"
	case own > 0 && held == own && (admin <= 0 || own < admin):
		return spendDollars(held) + " (their own)"
	case costledger.PersonOverride(person) > 0:
		return spendDollars(held) + " (set for them)"
	}
	return spendDollars(held) + " (default)"
}

// spendDollars is usd as dollars and cents.
func spendDollars(usd float64) string { return fmt.Sprintf("$%.2f", usd) }

// --- Billing tag ----------------------------------------------------------
//
// While a Bedrock tier bills each person separately (its "Bill each person
// separately" role, Admin > Models), each person's calls carry a tag on the
// AWS bill: their Billing tag, else their username. Set here, on their row,
// beside their limit (docs/design/bedrock-billing-profiles.md).

// billsEachPerson reports whether a Bedrock tier bills each person
// separately, which is when the Billing tag means anything.
func (a *AdminApp) billsEachPerson() bool {
	if a.db == nil {
		return false
	}
	for _, table := range []string{LLMTable, LeadLLMTable} {
		var provider, role string
		a.db.Get(table, "provider", &provider)
		a.db.Get(table, "bill_role", &role)
		if strings.EqualFold(strings.TrimSpace(provider), "bedrock") && strings.TrimSpace(role) != "" {
			return true
		}
	}
	return false
}

// billingTagText is the line under person's name: the tag their calls carry.
func billingTagText(person string) string {
	if t := costledger.BillingTag(person); t != "" {
		return "Billing tag: " + t
	}
	return "Billing tag: " + person + " (their username)"
}

// billingTagForm is the Billing tag dialog on a person's row.
func billingTagForm() ui.FormPanel {
	return ui.FormPanel{
		Source:      "api/spending/billing-tag?person={person}",
		PostURL:     "api/spending/billing-tag?person={person}",
		SubmitLabel: "Save",
		Invalidate:  []string{"api/spending/people"},
		Fields: []ui.FormField{{Field: "billing_tag", Label: "Billing tag", Type: "text", Placeholder: "their username",
			Help: "What this person's Bedrock calls are tagged with on the AWS bill. Blank: their username.",
			Detail: "Set a department or cost-centre code to group several people under one line of the bill, or an opaque id to keep names off it. " +
				"Letters, digits, spaces and _ . : / = + - @ are kept as typed; anything else becomes -. A change applies to their next session, within the hour."}},
	}
}

func (a *AdminApp) handleBillingTag(c *jsonapi.Call) (any, error) {
	p := strings.TrimSpace(c.R.URL.Query().Get("person"))
	if p == "" {
		return nil, jsonapi.BadRequest("person required")
	}
	return map[string]string{"person": p, "billing_tag": costledger.BillingTag(p)}, nil
}

func (a *AdminApp) handleBillingTagSave(c *jsonapi.Call, in struct {
	BillingTag string `json:"billing_tag"`
}) (any, error) {
	p := strings.TrimSpace(c.R.URL.Query().Get("person"))
	if p == "" {
		return nil, jsonapi.BadRequest("person required")
	}
	v := strings.TrimSpace(in.BillingTag)
	if len([]rune(v)) > 256 {
		return nil, jsonapi.BadRequest("a Billing tag is at most 256 characters")
	}
	costledger.SetBillingTag(p, v)
	what := "their username"
	if v != "" {
		what = fmt.Sprintf("%q", v)
	}
	RecordActivity(c.R, activity.Settings, c.User, "set the Billing tag of "+p+" to "+what)
	return map[string]string{"person": p, "billing_tag": v}, nil
}

// untaggedText is how many of person's calls went out untagged this month and
// the last reason, after their Billing tag; "" when none did.
func untaggedText(month, person string) string {
	u := costledger.UntaggedIn(month, person)
	if u.Calls == 0 {
		return ""
	}
	reason := u.Reason
	if r := []rune(reason); len(r) > 160 {
		reason = string(r[:160]) + "..."
	}
	calls := "calls"
	if u.Calls == 1 {
		calls = "call"
	}
	return fmt.Sprintf("; %d %s untagged this month, last %s: %s", u.Calls, calls, u.Last.Format("2 Jan 15:04"), reason)
}
