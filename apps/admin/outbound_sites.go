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

// outboundSiteRow is one site on the admin list.
type outboundSiteRow struct {
	ID     string `json:"_id"`
	Host   string `json:"host"`
	Policy string `json:"_policy"`
}

// outboundSiteIn is the add form, a row's segmented control ({_policy}), or
// both.
type outboundSiteIn struct {
	Site   string `json:"site"`
	Value  string `json:"value"`
	Policy string `json:"_policy"`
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
}

// --- package sources ----------------------------------------------------------
//
// The hosts a command's proxy connects to without anybody's decision
// (core/package_sources.go): the built-in list, less what the administrator
// removed, plus what they added.

const packageSourcesSource = "api/package-sources"

// packageSourceRow is one host on the package source list.
type packageSourceRow struct {
	ID      string `json:"_id"`
	Host    string `json:"host"`
	Kind    string `json:"kind"`
	State   string `json:"state"`
	Removed bool   `json:"removed"`
}

func (a *AdminApp) handlePackageSources(c *jsonapi.Call) ([]packageSourceRow, error) {
	out := []packageSourceRow{}
	for _, p := range AdminSites.PackageSources().List(RootDB) {
		r := packageSourceRow{ID: p.Host, Host: p.Host, Kind: "Added", State: "In use", Removed: p.Removed}
		if p.BuiltIn {
			r.Kind = "Built-in"
		}
		if p.Removed {
			r.State = "Removed"
		}
		out = append(out, r)
	}
	return out, nil
}

// handlePackageSourceAdd adds a site from the form, or puts a removed
// built-in back (?host= from its row, whose button posts no body).
func (a *AdminApp) handlePackageSourceAdd(c *jsonapi.Call, in *outboundSiteIn) (map[string]string, error) {
	raw := strings.TrimSpace(c.R.URL.Query().Get("host"))
	if raw == "" && in != nil {
		raw = in.Site
	}
	host, why := SiteFromInput(raw)
	if why != "" {
		return nil, jsonapi.BadRequest(why)
	}
	if net.ParseIP(host) != nil {
		return nil, jsonapi.BadRequest("name the site, like registry.example.org, not an address: a package source is trusted by its name")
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
	msg := "Every built-in package source is already in use."
	if n == 1 {
		msg = "Put back 1 built-in package source."
	} else if n > 1 {
		msg = fmt.Sprintf("Put back %d built-in package sources.", n)
	}
	return map[string]any{"restored": n, "message": msg}, nil
}

// packageSourcesSection is the list, its add form and Restore defaults, on
// the Oversight tab after the sites agents may send to.
func packageSourcesSection() ui.Section {
	return ui.Section{
		Title:    "Package sources",
		Subtitle: "Sites a command may download from through gohort's proxy without asking anyone: where npm, pip, go, cargo and gem fetch packages.",
		Detail: "A command in the sandbox has no network of its own. Package installers reach the internet through gohort's proxy, which connects only to the sites listed here and to sites an owner has trusted for their agent. Any other connection is refused, and the command is told which site and who can allow it.\n\n" +
			"The built-in sites come with gohort and stay current with each release. Removing one stops installs that need it for everybody. Restore defaults puts back every built-in you removed and keeps the sites you added.\n\n" +
			"Add exact site names only: a site here covers that name, not others under the same domain. A Never under Sites agents may send to still wins over this list.",
		Body: ui.Stack{Children: []ui.Component{
			ui.Table{
				Source:    packageSourcesSource,
				RowKey:    "_id",
				EmptyText: "No package sources.",
				Columns: []ui.Col{
					{Field: "host", Label: "Site"},
					{Field: "kind", Label: "From", Flex: 0, Mute: true},
					{Field: "state", Label: "State", Flex: 0, Mute: true},
				},
				RowActions: []ui.RowAction{{
					Type: "button", Label: "Remove", Variant: "danger", Method: "DELETE", HideIf: "removed",
					PostTo:  packageSourcesSource + "?host={host}",
					Confirm: "Stop commands downloading from this site without asking? Installs that need it will be refused until it is put back.",
				}, {
					Type: "button", Label: "Put back", OnlyIf: "removed",
					PostTo: packageSourcesSource + "?host={host}",
				}},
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
			ui.Button{
				Label: "Restore defaults", URL: packageSourcesSource + "/restore",
				Confirm:    "Put back every built-in package source that was removed? Sites you added stay.",
				Invalidate: []string{packageSourcesSource},
			},
		}},
	}
}

func (a *AdminApp) handleOutboundSites(c *jsonapi.Call) ([]outboundSiteRow, error) {
	out := []outboundSiteRow{}
	for _, e := range AdminSites.List(RootDB) {
		out = append(out, outboundSiteRow{ID: e.Target, Host: e.Target, Policy: e.Policy})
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
	host, why := SiteFromInput(in.Site)
	if why != "" {
		return nil, jsonapi.BadRequest(why)
	}
	policy, err := adminSitePolicy(in.Value)
	if err != nil {
		return nil, err
	}
	AdminSites.Set(RootDB, host, policy)
	Log("[outbound] %s set %s to %s for every user", c.User, host, policy)
	return map[string]string{"host": host, "policy": policy}, nil
}

func (a *AdminApp) handleOutboundSitePolicy(c *jsonapi.Call, in outboundSiteIn) (map[string]string, error) {
	host := strings.TrimSpace(c.R.URL.Query().Get("host"))
	if AdminSites.Policy(RootDB, host) == "" {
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
	AdminSites.Set(RootDB, host, policy)
	Log("[outbound] %s set %s to %s for every user", c.User, host, policy)
	return map[string]string{"host": host, "policy": policy}, nil
}

func (a *AdminApp) handleOutboundSiteRemove(c *jsonapi.Call, _ struct{}) (map[string]string, error) {
	host := strings.TrimSpace(c.R.URL.Query().Get("host"))
	if AdminSites.Policy(RootDB, host) == "" {
		return nil, jsonapi.NotFound("that site is not on the list")
	}
	AdminSites.Set(RootDB, host, "")
	Log("[outbound] %s removed %s from the list for every user", c.User, host)
	return map[string]string{"host": host}, nil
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
			"Owners keep their own lists on each agent's Security page (Network).",
		Body: ui.Stack{Children: []ui.Component{
			ui.Table{
				Source:    outboundSitesSource,
				RowKey:    "_id",
				EmptyText: "No sites decided for everyone. Each owner decides for their own agents.",
				Columns:   []ui.Col{{Field: "host", Label: "Site"}},
				RowActions: []ui.RowAction{{
					Type: "segmented", Field: "_policy", PostTo: outboundSitesSource + "/policy?host={host}",
					Options: adminSiteChoices,
				}, {
					Type: "button", Label: "Remove", Variant: "danger", Method: "DELETE",
					PostTo:  outboundSitesSource + "?host={host}",
					Confirm: "Take this site off the list? Each owner's own decision applies again.",
				}},
			},
			ui.FormPanel{
				PostURL:     outboundSitesSource,
				Method:      "POST",
				SubmitLabel: "Add",
				Fields: []ui.FormField{
					{Field: "site", Type: "text", Label: "Site",
						Help: "The site's address. A full link works too; only the site part is kept, and it covers that exact site, not others under the same domain."},
					{Field: "value", Type: "select", Label: "And then", Options: adminSiteChoices,
						Help: "Never refuses sending to it for every user. Always allow sends without asking, for every user who has not blocked it themselves."},
				},
			},
		}},
	}
}
