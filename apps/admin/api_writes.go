package admin

// Ask before writes through any API: the deployment's floor under every API
// key's own "Ask me first" setting (Secure().DeploymentAsksBeforeWrites). Off, and
// so each key's own setting, by default. Beside "Sites agents may send to",
// which governs writes to sites no key covers; this governs the rest.

import (
	"net/http"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/activity"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

const apiWritesSource = "api/api-writes"

// apiWritesSetting is the section's record.
type apiWritesSetting struct {
	Ask bool `json:"ask"`
}

func (a *AdminApp) registerAPIWritesRoutes(sub *http.ServeMux) {
	sub.HandleFunc("/"+apiWritesSource, jsonapi.Methods{
		"GET":  jsonapi.Get(a.db, a.handleAPIWrites, a.gate()),
		"POST": jsonapi.Post(a.db, a.handleAPIWritesSave, a.gate()),
	}.Serve)
}

func (a *AdminApp) handleAPIWrites(c *jsonapi.Call) (apiWritesSetting, error) {
	return apiWritesSetting{Ask: Secure().DeploymentAsksBeforeWrites()}, nil
}

func (a *AdminApp) handleAPIWritesSave(c *jsonapi.Call, in apiWritesSetting) (apiWritesSetting, error) {
	v := map[bool]string{true: "on", false: "off"}[in.Ask]
	a.db.Set(WebTable, "ask_before_api_writes", v)
	adminChange(c.R, activity.Settings, "set ask_before_api_writes=%s", v)
	return apiWritesSetting{Ask: Secure().DeploymentAsksBeforeWrites()}, nil
}

func apiWritesSection() ui.Section {
	return ui.Section{
		Title:    "Writes Through an API",
		Subtitle: "Whether a change sent through somebody's API key asks them first, whatever the key is set to.",
		Detail: "Each API key has its own Ask me first setting (Never, Before a write, Before every call), and a new key starts at Never: an agent's POST, PUT, PATCH or DELETE through it goes out without asking. On here, every key asks before a write, as Before a write does: in a chat the person gets an Allow once or Deny card, and in a run nobody is watching (a schedule, a channel message) the write waits in their approval queue. A key set to Before every call still asks before every call.\n\n" +
			"Reads are not asked about: GET, HEAD and OPTIONS, and the calls a key's owner listed as ones that only read (a search sent as a POST), where the tool fixes the call's address.\n\n" +
			"Not covered: MCP servers. Every MCP request is a POST, reads included, so it is the server's tools whose names suggest a change that ask in the chat instead. Writes to a site no key covers are governed by Sites agents may send to, below.",
		Body: ui.FormPanel{
			Source:      apiWritesSource,
			PostURL:     apiWritesSource,
			SubmitLabel: "Save",
			Fields: []ui.FormField{
				{Field: "ask", Label: "Ask before writes through any API", Type: "toggle",
					Help: "Default off: each key's own setting decides. Turn on for a deployment handling customer data."},
			},
		},
	}
}
