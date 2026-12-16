// A skill's Agents: which of the person's agents may use it, read and set
// from the skill's card, as a tool's Agents is from the tool's. An agent's
// own Skills tab sets the same thing from the agent's side; both edit the
// agent's list of skills, through the "skill" scope provider (orchestrate
// skill_def_tool.go), so they always agree.
package extensions

import (
	"net/http"
	"slices"
	"strings"

	. "github.com/cmcoffee/gohort/core"
	"github.com/cmcoffee/gohort/core/jsonapi"
	"github.com/cmcoffee/gohort/core/ui"
)

// skillScope is the person's agents a skill can be given to, each on when
// it has the skill; false when it is not a skill of theirs.
func skillScope(user, id string) (ToolScopeState, bool) {
	prov, ok := ScopeProviderFor("skill")
	if !ok {
		return ToolScopeState{}, false
	}
	return prov.State(AuthDB(), user, strings.TrimSpace(id))
}

// skillAgentOptions are the agents to tick: a sub-agent shown under its
// parent, as a tool's Agents shows them.
func skillAgentOptions(st ToolScopeState) []ui.SelectOption {
	names := map[string]string{}
	for _, a := range st.Agents {
		names[a.ID] = a.Name
	}
	out := []ui.SelectOption{}
	for _, a := range st.Agents {
		label := a.Name
		if p := names[a.ParentID]; p != "" {
			label = p + " ▸ " + a.Name
		}
		out = append(out, ui.SelectOption{Value: a.ID, Label: label})
	}
	return out
}

// skillAgentsOn are the ids of the agents that have the skill.
func skillAgentsOn(st ToolScopeState) []string {
	out := []string{}
	for _, a := range st.Agents {
		if a.On {
			out = append(out, a.ID)
		}
	}
	return out
}

// skillAgentLine is who has the skill, for its card: blank when nobody, so
// the card leaves the line out.
func skillAgentLine(user, id string) string {
	st, ok := skillScope(user, id)
	if !ok {
		return ""
	}
	var names []string
	for _, a := range st.Agents {
		if a.On {
			names = append(names, a.Name)
		}
	}
	return strings.Join(names, ", ")
}

// handleSkillAgents answers GET ?id= with the dialog's record {agents}, and
// GET ?id=&options=1 with the agents to tick.
func (T *Extensions) handleSkillAgents(c *jsonapi.Call) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	c.W.Header().Set("Cache-Control", "no-store")
	st, ok := skillScope(c.User, id)
	if !ok {
		return nil, jsonapi.NotFound("you have no skill " + id)
	}
	if c.R.URL.Query().Get("options") != "" {
		return skillAgentOptions(st), nil
	}
	return map[string]any{"agents": skillAgentsOn(st)}, nil
}

// handleSkillAgentsSet saves the dialog: the skill is given to the agents
// ticked and taken from the ones not. Only agents that changed are saved;
// an id that is not one of the person's agents is refused.
func (T *Extensions) handleSkillAgentsSet(c *jsonapi.Call, body *struct {
	Agents []string `json:"agents"`
}) (any, error) {
	id := strings.TrimSpace(c.R.URL.Query().Get("id"))
	if body == nil {
		return nil, jsonapi.BadRequest("bad request")
	}
	st, ok := skillScope(c.User, id)
	if !ok {
		return nil, jsonapi.NotFound("you have no skill " + id)
	}
	prov, _ := ScopeProviderFor("skill")
	known := map[string]bool{}
	for _, a := range st.Agents {
		known[a.ID] = true
	}
	for _, want := range body.Agents {
		if !known[want] {
			return nil, jsonapi.BadRequest("agent " + want + " is not one of yours this skill can be given to")
		}
	}
	for _, a := range st.Agents {
		on := slices.Contains(body.Agents, a.ID)
		if on == a.On {
			continue
		}
		if err := prov.Set(AuthDB(), c.User, id, a.ID, on); err != nil {
			return nil, jsonapi.BadRequest(err.Error())
		}
	}
	return jsonapi.Empty(http.StatusNoContent), nil
}

// skillAgentsDialog is the Agents action on a skill's card, under More. A skill
// published to everyone reaches everybody's turns, so it has none.
func skillAgentsDialog() ui.RowAction {
	a := ui.ModalActionIf("Agents", "", "published", ui.FormPanel{
		Source:      "api/skill-agents?id={id}",
		PostURL:     "api/skill-agents?id={id}",
		SubmitLabel: "Save",
		Fields: []ui.FormField{
			{Field: "agents", Type: "checklist", Label: "Agents that may use it",
				OptionsSource: "api/skill-agents?id={id}&options=1",
				Placeholder:   "(you have no agents yet)",
				Help:          "A skill acts only on an agent that has it. Each agent's Skills tab changes the same list."},
		},
		Invalidate: []string{"api/skills"},
	})
	// Under More, as a tool card's extras are: the card names who has it.
	a.Group = toolMoreMenu
	return a
}
