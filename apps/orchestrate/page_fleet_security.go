// The standing decisions an owner has made about every one of their agents.
//
// A contact policy, a delegation policy and a tool's ask-mark are each read
// agent-first and then fleet-wide, so a decision recorded here reaches an
// agent that has decided nothing. Each one is a row somebody promoted from a
// single agent to all of them, and each can be narrowed back.
//
// THE SETTINGS ARE NOT HERE ANY MORE. This page used to carry a second copy of
// the defaults chain - the workspace ceiling and the four share layers, per
// owner - and it was one rung too many. Two pages answered the same question,
// an owner reading theirs could not see the deployment's, and the layer bought
// nothing a per-agent answer did not already buy. There is one default now,
// an administrator sets it, and the per-agent control names the value it
// resolves to rather than pointing at another page. See
// deployment_defaults.go.
//
// What is left is not a settings page and does not pretend to be one: every
// row here is a decision, with the agent it came from still recorded.

package orchestrate

import (
	"net/http"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/ui"
)

// fleetSecurityID is the reserved id in the agent path that means "all of
// them". Not an agent, and an agent cannot be named it: the route checks this
// before it looks anything up.
const fleetSecurityID = "all"

func (T *OrchestrateApp) renderFleetSecurity(w http.ResponseWriter, r *http.Request, user string, udb Database) {
	// scope=fleet on every source: these are the rows that bind every agent,
	// and mixing an agent's own into a page about all of them is the confusion
	// the per-agent page was split to end.
	decisions := func(kind string) string {
		return T.WebPrefix() + "/api/console/permissions?kind=" + kind + "&scope=fleet"
	}
	policyURL := T.WebPrefix() + "/api/console/permissions/policy?id={_id}"
	removeURL := T.WebPrefix() + "/api/console/permissions/remove?id={_id}"
	ladder := func() []ui.RowAction {
		return []ui.RowAction{{
			Type: "segmented", Field: "_policy", PostTo: policyURL,
			Options: permissionLadder(),
		}, {
			Type: "button", Label: "Remove", Variant: "danger", OnlyIf: "_managed",
			PostTo:  removeURL,
			Confirm: "Forget this decision entirely? Every agent returns to deciding it for itself.",
		}}
	}
	band := func(group, kind, empty string) ui.Section {
		return ui.Section{
			Group:    group,
			Title:    "Applies to every agent",
			Subtitle: "Read where an agent has decided nothing of its own. An agent that has is not changed by this.",
			Body: ui.Table{
				Source:     decisions(kind),
				RowKey:     "_id",
				EmptyText:  empty,
				Columns:    []ui.Col{{Field: "Who", Label: ""}, {Field: "Detail", Label: "", Mute: true}},
				RowActions: ladder(),
			},
		}
	}

	page := ui.Page{
		Title:     "Standing decisions: all agents",
		ShowTitle: true,
		BackURL:   T.WebPrefix() + "/",
		MaxWidth:  "980px",
		Tabbed:    true,
		Nav:       HubNav("/orchestrate"),
		Sections: []ui.Section{
			{
				Group:    "Tools",
				Title:    "Your tools in chat, on every agent",
				Subtitle: "Default, Always allow or Ask, for every agent that holds the tool.",
				Detail: "Ask stops the tool on every call on every agent, with Allow once and Deny and nothing that sticks; no agent can set it lower. " +
					"Always allow is the answer for an agent with none of its own, and an agent can still be given its own. " +
					"Default leaves it to each agent's row, and then to the tool's own default, whose question may offer Always allow.",
				Body: ui.Table{
					Source:    decisions("tools"),
					RowKey:    "_id",
					EmptyText: "No tools of yours yet.",
					Columns:   []ui.Col{{Field: "Who", Label: "Tool"}, {Field: "Detail", Label: "", Mute: true}},
					RowActions: []ui.RowAction{{
						Type: "segmented", Field: "_policy", PostTo: policyURL,
						Options: toolPermissionLadderNoNever(),
					}},
				},
			},
			{
				Group:    "Tools",
				Title:    "Agents that take every new tool",
				Subtitle: "Each of these loads every custom tool you approve from now on, the day you approve it, whatever it does.",
				Detail: "That includes a tool that runs shell commands. It is how agents made before this choice existed still work; agents made since start with it off.\n\n" +
					"Stop keeps the custom tools an agent has now, and a tool you approve later reaches it only when you give it: tick it in the agent's Tools list, or scope the tool to it. " +
					"It is the same switch as \"New custom tools join on their own\" on the agent's Security page, which turns it back on. gohort's own tools, connectors and your desktop's tools are not affected.",
				Body: ui.Stack{Children: []ui.Component{
					ui.Table{
						Source:    T.WebPrefix() + "/api/agents/new-tools",
						RowKey:    "id",
						EmptyText: "None. Every agent of yours takes a new custom tool only when you give it.",
						Columns:   []ui.Col{{Field: "Who", Label: "Agent"}, {Field: "Detail", Label: "", Mute: true}},
						RowActions: []ui.RowAction{{Type: "button", Label: "Stop", PostTo: T.WebPrefix() + "/api/agents/new-tools/stop?id={id}",
							Invalidate: []string{T.WebPrefix() + "/api/agents/new-tools/action"}}},
					},
					ui.ActionList{
						Source:     T.WebPrefix() + "/api/agents/new-tools/action",
						PostTo:     T.WebPrefix() + "/api/agents/new-tools/stop",
						ButtonText: "Stop for all",
						Confirm:    "Stop every agent listed from taking custom tools you approve later? Each keeps the tools it has now.",
						ReloadSelf: true,
						Invalidate: []string{T.WebPrefix() + "/api/agents/new-tools"},
					},
				}},
			},
			band("Access", "access", "No contact decision binds every agent."),
			band("Delegation", "delegation", "No delegation decision binds every agent."),
			{
				Group:    "Requests",
				Title:    "Waiting on you",
				Subtitle: "Across every agent. A run has stopped and is holding for an answer.",
				Body: ui.Table{
					Source:    T.WebPrefix() + "/api/console/permissions?kind=requests",
					RowKey:    "_id",
					EmptyText: "Nothing is waiting.",
					Columns: []ui.Col{
						{Field: "Who", Label: ""},
						{Field: "Detail", Label: "", Mute: true},
						{Field: "Requested", Label: "Asked", Mute: true},
					},
					// The dashboard's Waiting on you opens this page: the
					// requests come with what answers them.
					RowActions: requestActions(T),
				},
			},
		},
	}
	page.ServeHTTP(w, r)
}
