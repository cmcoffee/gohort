package admin

// Sites whose certificate is not checked: the administrator's exceptions to
// a page fetch checking a site's certificate (core/authorizations.go,
// AdminSites.CertExceptions). A fetch from a private address is never
// checked; these are for a public site whose certificate is broken, or for
// turning the check off everywhere.

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

const (
	certExceptionsSource = "api/cert-exceptions"       // list, add, remove
	certEverySource      = "api/cert-exceptions/every" // the switch for every site
)

// certExceptionRow is one site or whole domain on the list.
type certExceptionRow struct {
	ID     string `json:"_id"`
	Host   string `json:"host"`
	Covers string `json:"covers"`
}

// certEveryState is the switch's form.
type certEveryState struct {
	Check bool `json:"check"`
}

func (a *AdminApp) registerCertExceptionRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/"+certExceptionsSource, jsonapi.Methods{
		"GET":    jsonapi.Get(a.db, a.handleCertExceptions, a.gate()),
		"POST":   jsonapi.Post(a.db, a.handleCertExceptionAdd, a.gate()),
		"DELETE": jsonapi.Delete(a.db, a.handleCertExceptionRemove, a.gate()),
	}.Serve)
	sub.HandleFunc("/"+certEverySource, jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleCertEvery, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleCertEverySave, a.gate()),
	}.Serve)
}

func (a *AdminApp) handleCertExceptions(c *jsonapi.Call) ([]certExceptionRow, error) {
	out := []certExceptionRow{}
	for _, e := range AdminSites.CertExceptions().List(RootDB) {
		row := certExceptionRow{ID: e.Host, Host: e.Host, Covers: "This site"}
		if e.Domain {
			row.Covers = "Whole domain"
		}
		out = append(out, row)
	}
	return out, nil
}

func (a *AdminApp) handleCertExceptionAdd(c *jsonapi.Call, in outboundSiteIn) (map[string]string, error) {
	host, why := SiteFromInput(in.Site)
	if why != "" {
		return nil, jsonapi.BadRequest(why)
	}
	domain := in.Covers == siteKindDomain
	if err := AdminSites.CertExceptions().Add(RootDB, host, domain); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	what := host
	if domain {
		what = "every site under " + host
	}
	Warn("[fetch] %s stopped certificate checks for %s", c.User, what)
	return map[string]string{"message": "Certificates from " + what + " are no longer checked."}, nil
}

func (a *AdminApp) handleCertExceptionRemove(c *jsonapi.Call, _ struct{}) (map[string]string, error) {
	host := strings.TrimSpace(c.R.URL.Query().Get("host"))
	if host == "" {
		return nil, jsonapi.BadRequest("host required")
	}
	AdminSites.CertExceptions().Remove(RootDB, host)
	Log("[fetch] %s put certificate checks back for %s", c.User, host)
	return map[string]string{"message": "Certificates from " + host + " are checked again."}, nil
}

func (a *AdminApp) handleCertEvery(c *jsonapi.Call) (certEveryState, error) {
	return certEveryState{Check: !AdminSites.CertExceptions().EveryOff(RootDB)}, nil
}

func (a *AdminApp) handleCertEverySave(c *jsonapi.Call, in certEveryState) (certEveryState, error) {
	was := AdminSites.CertExceptions().EveryOff(RootDB)
	AdminSites.CertExceptions().SetEveryOff(RootDB, !in.Check)
	switch {
	case !in.Check && !was:
		Warn("[fetch] %s turned certificate checks off for every site fetched", c.User)
	case in.Check && was:
		Log("[fetch] %s turned certificate checks back on for every site fetched", c.User)
	}
	return certEveryState{Check: in.Check}, nil
}

// certExceptionsSection is the switch, the list and the add form, on the
// Oversight tab after Package Sources.
func certExceptionsSection() ui.Section {
	return ui.Section{
		Title:    "Sites Whose Certificate Is Not Checked",
		Subtitle: "Exceptions to a page fetch checking that a site is who it says it is.",
		Detail: "When an agent reads a web page (fetch_url), gohort checks the site's certificate, so nobody between here and the site can hand the agent a page of their own. A server on this network, at a private address (10.x, 172.16-31.x, 192.168.x), is not checked: those often carry a certificate of their own making.\n\n" +
			"Add a public site here when its certificate is broken (expired, or issued for another name) and agents still need to read it. Whole domain covers every site under it. Turning checks off for every site is how fetches read before certificates were checked; it is for a deployment whose network replaces certificates on the way out.\n\n" +
			"Not covered: calls through an API credential, which has its own Allow self-signed / skip TLS verification setting, and pages read through the browser, which check certificates as a browser does.",
		Body: ui.Stack{Children: []ui.Component{
			ui.FormPanel{
				Source:      certEverySource,
				PostURL:     certEverySource,
				Method:      "POST",
				SubmitLabel: "Save",
				Fields: []ui.FormField{
					{Field: "check", Label: "Check certificates on every site", Type: "toggle",
						Help: "Default on. Off, no fetch checks a certificate, and the list below does not matter."},
				},
			},
			ui.Table{
				Source:    certExceptionsSource,
				RowKey:    "_id",
				EmptyText: "None added: every public site's certificate is checked.",
				Columns:   []ui.Col{{Field: "host", Label: "Site"}, {Field: "covers", Label: "Covers"}},
				RowActions: []ui.RowAction{{
					Type: "button", Label: "Remove", Variant: "danger", Method: "DELETE",
					PostTo:  certExceptionsSource + "?host={host}",
					Confirm: "Check this site's certificate again? Fetches from it fail while its certificate is broken.",
				}},
			},
			ui.FormPanel{
				PostURL:     certExceptionsSource,
				Method:      "POST",
				SubmitLabel: "Add",
				Fields: []ui.FormField{
					{Field: "site", Type: "text", Label: "Site",
						Help: "The site whose certificate is broken. A full link works too; only the site part is kept."},
					{Field: "covers", Type: "select", Label: "Covers", Options: siteCoverChoices},
				},
			},
		}},
	}
}
