package admin

// Sites for every user: the administrator's Always allow and Never for
// sending to a site (core/authorizations.go, AdminSites). A Never
// here refuses for everyone, over an owner's Always allow and the built-in
// package registries; an Always allow here gives way to an owner's own Never.
// What it governs is what each owner's list governs: a POST, PUT, PATCH or
// DELETE to a site no API credential covers, and an HTTPS connection through
// a script's proxy. Reads are not checked.

import (
	"fmt"
	"net"
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

const outboundSitesSource = "api/outbound-sites"

// outboundSiteRow is one site or whole domain on the admin list.
type outboundSiteRow struct {
	ID     string `json:"_id"`
	Host   string `json:"host"`
	Kind   string `json:"kind"`   // siteKindSite | siteKindDomain, what the row's controls send back
	Covers string `json:"covers"` // the Covers column
	Policy string `json:"_policy"`
}

// outboundSiteIn is the add form, a row's segmented control ({_policy}), or
// both.
type outboundSiteIn struct {
	Site   string `json:"site"`
	Covers string `json:"covers"`
	Value  string `json:"value"`
	Policy string `json:"_policy"`
}

// What an entry on the list covers: one site, or a whole domain.
const (
	siteKindSite   = "site"
	siteKindDomain = "domain"
)

// siteCoverChoices is the add form's Covers.
var siteCoverChoices = []ui.SelectOption{
	{Value: siteKindSite, Label: "This site"},
	{Value: siteKindDomain, Label: "Whole domain"},
}

// siteEntryAt is the entry a row's control names: ?host= and ?kind=.
func siteEntryAt(c *jsonapi.Call) PolicyEntry {
	q := c.R.URL.Query()
	return PolicyEntry{Target: strings.TrimSpace(q.Get("host")), Domain: q.Get("kind") == siteKindDomain}
}

// siteEntryName is how the log names an entry.
func siteEntryName(e PolicyEntry) string {
	if e.Domain {
		return "the whole domain " + e.Target
	}
	return e.Target
}

func (a *AdminApp) registerOutboundSiteRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/"+outboundSitesSource, jsonapi.Methods{
		"GET":    jsonapi.Get(a.db, a.handleOutboundSites, a.gate()),
		"POST":   jsonapi.Post(a.db, a.handleOutboundSiteAdd, a.gate()),
		"DELETE": jsonapi.Delete(a.db, a.handleOutboundSiteRemove, a.gate()),
	}.Serve)
	sub.HandleFunc("/"+outboundSitesSource+"/policy", jsonapi.Post(a.db, a.handleOutboundSitePolicy, a.gate()))
	sub.HandleFunc("/"+packageSourcesSource, jsonapi.Methods{
		"GET":    jsonapi.Get(a.db, a.handlePackageSources, a.gate()),
		"POST":   jsonapi.Post(a.db, a.handlePackageSourceAdd, a.gate()),
		"DELETE": jsonapi.Delete(a.db, a.handlePackageSourceRemove, a.gate()),
	}.Serve)
	sub.HandleFunc("/"+packageSourcesSource+"/restore", jsonapi.Post(a.db, a.handlePackageSourcesRestore, a.gate()))
	sub.HandleFunc("/"+packageBuiltinSource, jsonapi.Get(a.db, a.handlePackageBuiltins, a.gate()))
}

// --- package sources ----------------------------------------------------------
//
// The hosts a command's proxy connects to without anybody's decision
// (core/authorizations.go, AdminSites.PackageSources): the built-in list,
// less what the administrator removed, plus what they added. Shown as two
// lists, built-in and added; a removed site leaves its list, and Restore
// defaults brings the built-ins back.

const (
	packageSourcesSource = "api/package-sources"         // added: list, add, and remove any
	packageBuiltinSource = "api/package-sources/builtin" // built-ins in use
)

// packageSourceRow is one host on either list.
type packageSourceRow struct {
	ID   string `json:"_id"`
	Host string `json:"host"`
}

// packageSourceRows is the hosts in use on one list: the built-ins, or the
// ones the administrator added.
func packageSourceRows(builtIn bool) []packageSourceRow {
	out := []packageSourceRow{}
	for _, p := range AdminSites.PackageSources().List(RootDB) {
		if p.BuiltIn == builtIn && !p.Removed {
			out = append(out, packageSourceRow{ID: p.Host, Host: p.Host})
		}
	}
	return out
}

func (a *AdminApp) handlePackageSources(c *jsonapi.Call) ([]packageSourceRow, error) {
	return packageSourceRows(false), nil
}

func (a *AdminApp) handlePackageBuiltins(c *jsonapi.Call) ([]packageSourceRow, error) {
	return packageSourceRows(true), nil
}

// handlePackageSourceAdd adds a site from the form. A built-in that was
// removed comes back to the built-in list.
func (a *AdminApp) handlePackageSourceAdd(c *jsonapi.Call, in outboundSiteIn) (map[string]string, error) {
	host, why := SiteFromInput(in.Site)
	if why != "" {
		return nil, jsonapi.BadRequest(why)
	}
	if net.ParseIP(host) != nil {
		return nil, jsonapi.BadRequest("name the site, like registry.example.org, not an address: a package source is trusted by its name")
	}
	if AdminSites.PackageSources().Allowed(RootDB, host) {
		return nil, jsonapi.BadRequest(host + " is already a package source")
	}
	if err := AdminSites.PackageSources().Add(RootDB, host); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[outbound] %s made %s a package source for every user", c.User, host)
	return map[string]string{"host": host}, nil
}

func (a *AdminApp) handlePackageSourceRemove(c *jsonapi.Call, _ struct{}) (map[string]string, error) {
	host := strings.ToLower(strings.TrimSpace(c.R.URL.Query().Get("host")))
	if !AdminSites.PackageSources().Allowed(RootDB, host) {
		return nil, jsonapi.NotFound("that site is not a package source")
	}
	AdminSites.PackageSources().Remove(RootDB, host)
	Log("[outbound] %s took %s off the package sources for every user", c.User, host)
	return map[string]string{"host": host}, nil
}

func (a *AdminApp) handlePackageSourcesRestore(c *jsonapi.Call, _ struct{}) (map[string]any, error) {
	n := AdminSites.PackageSources().RestoreDefaults(RootDB)
	Log("[outbound] %s restored the built-in package sources (%d put back)", c.User, n)
	msg := "Every built-in package source is already on the list."
	if n == 1 {
		msg = "Put back 1 built-in package source."
	} else if n > 1 {
		msg = fmt.Sprintf("Put back %d built-in package sources.", n)
	}
	return map[string]any{"restored": n, "message": msg}, nil
}

// packageSourceRemove is a row's Remove, on either list.
func packageSourceRemove(confirm string) ui.RowAction {
	return ui.RowAction{
		Type: "button", Label: "Remove", Variant: "danger", Method: "DELETE",
		PostTo: packageSourcesSource + "?host={host}", Confirm: confirm,
	}
}

// packageSourcesSection is the two lists, the add form and Restore
// defaults, on the Oversight tab after the sites agents may send to.
func packageSourcesSection() ui.Section {
	return ui.Section{
		Title:    "Package sources",
		Subtitle: "Sites a command may download from through gohort's proxy without asking anyone: where npm, pip, go, cargo and gem fetch packages.",
		Detail: "A command in the sandbox has no network of its own. Package installers reach the internet through gohort's proxy, which connects only to the sites listed here and to sites an owner has trusted for their agent. Any other connection is refused, and the command is told which site and who can allow it.\n\n" +
			"A site covers that exact name, not others under the same domain. A Never under Sites agents may send to still wins over these lists, and an agent whose workspace may not open connections reaches none of them.",
		Body: ui.Stack{Children: []ui.Component{
			ui.Subsection{
				Title:    "Built-in",
				Subtitle: "Come with gohort and stay current with each release. Removing one stops installs that need it, for everybody, until it is restored.",
				Body: ui.Stack{Children: []ui.Component{
					ui.Table{
						Source:     packageBuiltinSource,
						RowKey:     "_id",
						EmptyText:  "Every built-in package source has been removed. Restore defaults puts them back.",
						Columns:    []ui.Col{{Field: "host", Label: "Site"}},
						RowActions: []ui.RowAction{packageSourceRemove("Take this built-in site off the list? Installs that need it will be refused until Restore defaults puts it back.")},
					},
					ui.Button{
						Label: "Restore defaults", URL: packageSourcesSource + "/restore",
						Confirm:    "Put back every built-in package source that was removed? Sites added by an administrator stay.",
						Invalidate: []string{packageBuiltinSource},
					},
				}},
			},
			ui.Subsection{
				Title:    "Added by an administrator",
				Subtitle: "Sites this deployment trusts beyond the built-ins, such as a company mirror.",
				Body: ui.Stack{Children: []ui.Component{
					ui.Table{
						Source:     packageSourcesSource,
						RowKey:     "_id",
						EmptyText:  "None added.",
						Columns:    []ui.Col{{Field: "host", Label: "Site"}},
						RowActions: []ui.RowAction{packageSourceRemove("Take this site off the list? Installs that need it will be refused.")},
					},
					ui.FormPanel{
						PostURL:     packageSourcesSource,
						Method:      "POST",
						SubmitLabel: "Add",
						Fields: []ui.FormField{
							{Field: "site", Type: "text", Label: "Site",
								Help: "The exact site packages are downloaded from. A full link works too; only the site part is kept."},
						},
					},
				}},
			},
		}},
	}
}

func (a *AdminApp) handleOutboundSites(c *jsonapi.Call) ([]outboundSiteRow, error) {
	out := []outboundSiteRow{}
	for _, e := range AdminSites.List(RootDB) {
		row := outboundSiteRow{ID: siteKindSite + ":" + e.Target, Host: e.Target, Kind: siteKindSite, Covers: "This site", Policy: e.Policy}
		if e.Domain {
			row.ID, row.Kind, row.Covers = siteKindDomain+":"+e.Target, siteKindDomain, "Whole domain"
		}
		out = append(out, row)
	}
	return out, nil
}

// adminSitePolicy is a posted choice as stored: allow or block, or why not.
func adminSitePolicy(v string) (string, error) {
	switch v = strings.TrimSpace(v); v {
	case PolicyAllow, PolicyBlock:
		return v, nil
	}
	return "", jsonapi.BadRequest("choose Always allow or Never")
}

func (a *AdminApp) handleOutboundSiteAdd(c *jsonapi.Call, in outboundSiteIn) (map[string]string, error) {
	domain := in.Covers == siteKindDomain
	site := in.Site
	if domain {
		// The way people write "everything under": the list takes the name.
		site = strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(site), "*."), ".")
	}
	host, why := SiteFromInput(site)
	if why != "" {
		return nil, jsonapi.BadRequest(why)
	}
	policy, err := adminSitePolicy(in.Value)
	if err != nil {
		return nil, err
	}
	e := PolicyEntry{Target: host, Policy: policy, Domain: domain}
	if err := AdminSites.Set(RootDB, e); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[outbound] %s set %s to %s for every user", c.User, siteEntryName(e), policy)
	return map[string]string{"host": host, "policy": policy}, nil
}

func (a *AdminApp) handleOutboundSitePolicy(c *jsonapi.Call, in outboundSiteIn) (map[string]string, error) {
	e := siteEntryAt(c)
	if AdminSites.Entry(RootDB, e.Target, e.Domain) == "" {
		return nil, jsonapi.NotFound("that site is not on the list")
	}
	value := strings.TrimSpace(c.R.URL.Query().Get("value"))
	if value == "" {
		value = in.Policy
	}
	policy, err := adminSitePolicy(value)
	if err != nil {
		return nil, err
	}
	e.Policy = policy
	if err := AdminSites.Set(RootDB, e); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[outbound] %s set %s to %s for every user", c.User, siteEntryName(e), policy)
	return map[string]string{"host": e.Target, "policy": policy}, nil
}

func (a *AdminApp) handleOutboundSiteRemove(c *jsonapi.Call, _ struct{}) (map[string]string, error) {
	e := siteEntryAt(c)
	if AdminSites.Entry(RootDB, e.Target, e.Domain) == "" {
		return nil, jsonapi.NotFound("that site is not on the list")
	}
	AdminSites.Set(RootDB, e)
	Log("[outbound] %s removed %s from the list for every user", c.User, siteEntryName(e))
	return map[string]string{"host": e.Target}, nil
}

// adminSiteChoices are the two decisions an administrator makes for a site;
// "Ask first" is what no decision means, so it is Remove.
var adminSiteChoices = []ui.SelectOption{
	{Value: PolicyAllow, Label: "Always allow"},
	{Value: PolicyBlock, Label: "Never"},
}

// outboundSitesSection is the list and its add form, on the Oversight tab
// beside the deployment's other rules for everyone (the outward
// capabilities above it).
func outboundSitesSection() ui.Section {
	return ui.Section{
		Title:    "Sites agents may send to",
		Subtitle: "For every user: Never refuses a site for everyone, Always allow trusts it for everyone. A site not listed is each owner's to decide.",
		Detail: "Covers what each owner's own list covers: a POST, PUT, PATCH or DELETE to a site none of the user's API credentials cover, from fetch_url, an api tool or a script, and an HTTPS connection through a script's proxy (pip, npm, Python requests), where gohort cannot see whether it reads or uploads. Reads are not checked.\n\n" +
			"Never here wins over everything: an owner's Always allow and the package sources below. Always allow here gives way to an owner who set the site to Never for their own agents.\n\n" +
			"An entry covers one site, or a whole domain: the domain and every site under it. The most specific entry decides, so a site beats its domain and eu.example.com beats example.com: trust a domain and still set one site under it to Never. A trusted domain includes every subdomain, those pointed at a vendor's servers or left pointing at nothing included, so trust the domain only when the whole of it is yours. Shared hosting, where anyone can publish a site (github.io and the like), takes Never as a whole domain but not Always allow.\n\n" +
			"Owners keep their own lists on each agent's Security page (Network).",
		Body: ui.Stack{Children: []ui.Component{
			ui.Table{
				Source:    outboundSitesSource,
				RowKey:    "_id",
				EmptyText: "No sites decided for everyone. Each owner decides for their own agents.",
				Columns:   []ui.Col{{Field: "host", Label: "Site"}, {Field: "covers", Label: "Covers", Mute: true}},
				RowActions: []ui.RowAction{{
					Type: "segmented", Field: "_policy", PostTo: outboundSitesSource + "/policy?host={host}&kind={kind}",
					Options: adminSiteChoices,
				}, {
					Type: "button", Label: "Remove", Variant: "danger", Method: "DELETE",
					PostTo:  outboundSitesSource + "?host={host}&kind={kind}",
					Confirm: "Take this site off the list? Each owner's own decision applies again.",
				}},
			},
			ui.FormPanel{
				PostURL:     outboundSitesSource,
				Method:      "POST",
				SubmitLabel: "Add",
				Fields: []ui.FormField{
					{Field: "site", Type: "text", Label: "Site",
						Help: "The site's address. A full link works too; only the site part is kept."},
					{Field: "covers", Type: "select", Label: "Covers", Options: siteCoverChoices, Default: siteKindSite,
						Help: "This site covers that exact site only. Whole domain covers it and every site under it."},
					{Field: "value", Type: "select", Label: "And then", Options: adminSiteChoices,
						Help: "Never refuses sending to it for every user. Always allow sends without asking, for every user who has not blocked it themselves."},
				},
			},
		}},
	}
}
