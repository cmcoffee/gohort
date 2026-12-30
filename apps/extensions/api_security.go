// An API's Security panel: who may use it and how, in one place.
//
// The answers used to be scattered: whether to ask first and whether it was
// locked to tools sat in Edit among the base URL and the header name, and who
// it was lent to was two more buttons on the row. Edit now says what the API
// IS; this says who may reach it:
//
//   - Who can use it: all my agents, only tools that declare it, or only
//     these agents (OnlyAgents, enforced with the rest of an agent's
//     credential deny-list, so it fails closed for every agent left off it);
//   - Ask first: never, before writes, or before every call;
//   - Other people: whether it may be lent, then who has it for reads and
//     for writes, and the recent calls made through it.

package extensions

import (
	"net/http"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// The answers to "who can use it".
const (
	apiReachAll    = "all"
	apiReachTools  = "tools"
	apiReachAgents = "agents"
)

// apiSecurity is the panel's record.
type apiSecurity struct {
	Reach      string   `json:"reach"`
	OnlyAgents []string `json:"only_agents"`
	Ask        string   `json:"ask"` // never | writes | always
	Lending    string   `json:"lending"`
	// DeploymentAsks says the administrator has every key ask before writes
	// (Secure().DeploymentAsksBeforeWrites), so Never acts as Before a write. Shown,
	// never saved: the key keeps its own setting for when that is turned off.
	DeploymentAsks bool `json:"deployment_asks"`
}

func apiSecurityOf(c SecureCredential) apiSecurity {
	out := apiSecurity{Reach: apiReachAll, OnlyAgents: append([]string{}, c.OnlyAgents...), Ask: "never", Lending: c.Lending,
		DeploymentAsks: Secure().DeploymentAsksBeforeWrites()}
	switch {
	case c.Secured:
		out.Reach = apiReachTools
	case len(c.OnlyAgents) > 0:
		out.Reach = apiReachAgents
	}
	switch {
	case c.RequiresConfirm:
		out.Ask = "always"
	case c.ConfirmWrites:
		out.Ask = "writes"
	}
	return out
}

// saveAPISecurity is POST api/credentials?action=security&name=.
func (T *Extensions) saveAPISecurity(call *jsonapi.Call, body apiSecurity) (any, error) {
	user := call.User
	name := strings.TrimSpace(call.R.URL.Query().Get("name"))
	c, found := Secure().LoadUser(user, name)
	if !found {
		return nil, jsonapi.NotFound("no such credential")
	}
	secured, agents := false, []string(nil)
	switch body.Reach {
	case apiReachAll, "":
	case apiReachTools:
		secured = true
	case apiReachAgents:
		for _, a := range body.OnlyAgents {
			if a = strings.TrimSpace(a); a != "" {
				agents = append(agents, a)
			}
		}
		if len(agents) == 0 {
			return nil, jsonapi.BadRequest("pick at least one agent, or choose All my agents")
		}
	default:
		return nil, jsonapi.BadRequest("who can use it must be all, tools or agents")
	}
	switch body.Ask {
	case "", "never":
		c.RequiresConfirm, c.ConfirmWrites = false, false
	case "writes":
		c.RequiresConfirm, c.ConfirmWrites = false, true
	case "always":
		c.RequiresConfirm, c.ConfirmWrites = true, false
	default:
		return nil, jsonapi.BadRequest("ask first must be never, writes or always")
	}
	switch body.Lending {
	case "", LendNone, LendRead, LendAny:
		c.Lending = body.Lending
	default:
		return nil, jsonapi.BadRequest("unknown lending setting")
	}
	// The record's own fields through Save (an empty secret keeps the stored
	// one); the lock and the agent list through their own setters, which Save
	// leaves alone.
	if err := Secure().Save(c.WithProvedSave(RequestIsAdmin(call.R)), ""); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if err := Secure().SetSecuredOwned(user, name, secured); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	if err := Secure().SetOnlyAgentsOwned(user, name, agents); err != nil {
		return nil, jsonapi.BadRequest(err.Error())
	}
	Log("[extensions] user=%q set security on API %q: reach=%s agents=%d ask=%s lending=%q", user, name, body.Reach, len(agents), body.Ask, c.Lending)
	return jsonapi.Empty(http.StatusNoContent), nil
}

// apiSecurityFields is the panel's form.
func apiSecurityFields() []ui.FormField {
	return []ui.FormField{
		{Field: "reach", Label: "Who can use it", Type: "select", Options: []ui.SelectOption{
			{Value: apiReachAll, Label: "All my agents"},
			{Value: apiReachTools, Label: "Only tools that declare it"},
			{Value: apiReachAgents, Label: "Only these agents"},
		},
			Help: "All my agents: each gets a fetch_url_<name> tool for it. Only tools: no such tool, it is reached only through tools you build that name it. Only these agents: the ones you pick below and their sub-agents, and no other.",
			Detail: "Only these agents is enforced wherever an agent runs: an agent not on the list loses this API's tools and cannot reach its host directly either. A sub-agent is covered by its parent's place on the list, and an API its parent has switched off is off for it too. " +
				"Builder you open yourself can always work on it. Builder sent a job by one of your agents can only if that agent is on the list. The secret is never handed to an agent or a tool either way; calls are signed server-side."},
		{Field: "only_agents", Label: "Agents that may use it", Type: "checklist",
			OptionsSource: "/orchestrate/api/console/agent-options", ShowWhen: "reach:agents"},
		{Field: "ask", Label: "Ask me first", Type: "select", Options: []ui.SelectOption{
			{Value: "never", Label: "Never"},
			{Value: "writes", Label: "Before a write (POST, PUT, PATCH, DELETE)"},
			{Value: "always", Label: "Before every call"},
		},
			Help:   "A write asks you first in the chat; in a run nobody is watching (a schedule, a channel message) it waits in your approval queue.",
			Detail: "Before every call suits anything that reaches real people or spends money. Before a write suits a key your agents mostly read with."},
		{Field: "deployment_asks_note", Type: "header", Label: "Your administrator has every key ask before a write",
			Help:     "So Never acts as Before a write here while that is on. What you choose is kept for when it is turned off.",
			ShowWhen: "deployment_asks"},
		{Field: "lending", Label: "May this be lent to other people?", Type: "select",
			Options: []ui.SelectOption{
				{Value: "", Label: "Not decided"},
				{Value: LendNone, Label: "Nobody — never lend this key"},
				{Value: LendRead, Label: "Readers only"},
				{Value: LendAny, Label: "Readers and writers"},
			},
			Help: "Your standing answer, as against who has it today (below).",
			Detail: "Nobody removes the lend options wherever they are offered, and refuses them wherever they are written. Readers only allows GET and HEAD through your key and refuses a write lend: what somebody writes through your credential arrives at the far end as YOU.\n\n" +
				"Tightening this takes back what it now forbids. Setting Nobody over a key two people hold takes it from both; narrowing to Readers only leaves them the key and takes the writing."},
	}
}
